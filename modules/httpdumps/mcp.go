package httpdumps

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/buggregator/server/v2/internal/mcptool"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// MCP tools to read captured HTTP requests: dumps sent to Buggregator, calls
// through its HTTP proxy (with the response) and requests to the mock server.

const (
	httpBodyDefault = 8000
	httpBodyMax     = 200_000
)

type httpListInput struct {
	Method       string `json:"method,omitempty" jsonschema:"HTTP method, any case"`
	Host         string `json:"host,omitempty" jsonschema:"Host the request was sent to contains this text, any case"`
	PathContains string `json:"path_contains,omitempty" jsonschema:"Path contains this text, any case"`
	Status       int    `json:"status,omitempty" jsonschema:"Response status code (proxied, replayed and mocked requests have one)"`
	MinStatus    int    `json:"min_status,omitempty" jsonschema:"Response status is at least this: 400 for every error answer. Proxied calls that got no answer have no status and are left out: list them with is_proxy true and look for error"`
	IsProxy      *bool  `json:"is_proxy,omitempty" jsonschema:"true: only calls through the HTTP proxy; false: everything else"`
	Project      string `json:"project,omitempty" jsonschema:"Project key"`
	Since        string `json:"since,omitempty" jsonschema:"Only requests received at or after this moment (RFC 3339 or unix seconds)"`
	Limit        int    `json:"limit,omitempty" jsonschema:"Requests to return, newest first (default 20, max 100)"`
}

type httpGetInput struct {
	UUID         string `json:"uuid" jsonschema:"Request uuid from http_list"`
	MaxBodyChars int    `json:"max_body_chars,omitempty" jsonschema:"Cut the request and the response body to this many bytes each (default 8000, max 200000)"`
}

func registerHTTPTools(server *sdkmcp.Server, db *sql.DB) {
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name: "http_list",
		Description: "HTTP requests Buggregator captured, newest first, without headers and bodies: dumps sent to it, calls your app made through its HTTP proxy (is_proxy, with status and duration_ms), requests sent again with http_dump_replay and requests to the mock server. " +
			"trace_id is set when the request carried a sentry-trace, traceparent or X-Trace-Id header. cut_by (server or client) is set when a proxied answer broke off in the middle, whatever its status. Then call http_get with a uuid.",
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in httpListInput) (*sdkmcp.CallToolResult, any, error) {
		list, err := listHTTP(ctx, db, in)
		if err != nil {
			return nil, nil, err
		}
		return mcptool.JSON(map[string]any{"requests": list}), nil, nil
	})

	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name:        "http_get",
		Description: "One captured HTTP request with headers, query, body and files, and the response when it went through the proxy or was sent again with http_dump_replay (what the mock server sent is under mock). When the answer broke off, the body is the part that arrived: a proxied call (by a mock rule with proxy_to too) then has response.cut, a request sent again has error. Long bodies are cut (body_total_bytes tells the full size).",
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in httpGetInput) (*sdkmcp.CallToolResult, any, error) {
		res, err := getHTTP(ctx, db, in.UUID, mcptool.Limit(in.MaxBodyChars, httpBodyDefault, httpBodyMax))
		if err != nil {
			return nil, nil, err
		}
		return mcptool.JSON(res), nil, nil
	})
}

// httpStatusSQL is the answer's status: the proxied response, else what the
// mock server sent; NULL for a plain dump.
const httpStatusSQL = `COALESCE(json_extract(payload, '$.response.status_code'), json_extract(payload, '$.mock.status'))`

func listHTTP(ctx context.Context, db *sql.DB, in httpListInput) ([]map[string]any, error) {
	query := `SELECT uuid, CAST(timestamp AS REAL), project, json_extract(payload, '$.request.method'),
			json_extract(payload, '$.host'), json_extract(payload, '$.request.uri'), ` + httpStatusSQL + `,
			json_extract(payload, '$.duration_ms'), json_extract(payload, '$.error'),
			json_extract(payload, '$.response.cut.by'),
			COALESCE(json_extract(payload, '$.proxy'), 0), json_type(payload, '$.mock') IS NOT NULL,
			(SELECT value FROM event_facets f WHERE f.uuid = events.uuid AND f.key = 'trace' LIMIT 1)
		FROM events WHERE type = 'http-dump' AND json_valid(payload)`
	var args []any
	where := func(cond string, arg any) {
		query += " AND " + cond
		args = append(args, arg)
	}
	if in.Project != "" {
		where("project = ?", in.Project)
	}
	if in.Since != "" {
		since, ok := mcptool.ParseTime(in.Since)
		if !ok {
			return nil, fmt.Errorf("since: not a time: %q (use RFC 3339 or unix seconds)", in.Since)
		}
		where("CAST(timestamp AS REAL) >= ?", since)
	}
	if in.Method != "" {
		where("json_extract(payload, '$.request.method') = ?", strings.ToUpper(in.Method))
	}
	if in.Host != "" {
		where("instr(lower(json_extract(payload, '$.host')), ?) > 0", strings.ToLower(in.Host))
	}
	if in.PathContains != "" {
		// Dumps stored before 2.24 have no leading slash in the path.
		where("instr('/' || ltrim(lower(json_extract(payload, '$.request.uri')), '/'), ?) > 0", strings.ToLower(in.PathContains))
	}
	if in.Status > 0 {
		where(httpStatusSQL+" = ?", in.Status)
	}
	if in.MinStatus > 0 {
		where(httpStatusSQL+" >= ?", in.MinStatus)
	}
	if in.IsProxy != nil {
		where("COALESCE(json_extract(payload, '$.proxy'), 0) = ?", *in.IsProxy)
	}
	query += " ORDER BY timestamp DESC LIMIT ?"
	args = append(args, mcptool.Limit(in.Limit, 20, 100))

	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to list requests: %w", err)
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var (
			uuid                                             string
			ts                                               float64
			project, method, host, uri, failed, cutBy, trace sql.NullString
			status                                           sql.NullInt64
			duration                                         sql.NullFloat64
			proxy, mock                                      bool
		)
		if err := rows.Scan(&uuid, &ts, &project, &method, &host, &uri, &status, &duration, &failed, &cutBy, &proxy, &mock, &trace); err != nil {
			return nil, err
		}
		item := map[string]any{
			"uuid": uuid, "time": mcptool.Time(ts), "project": project.String,
			"method": method.String, "host": host.String, "path": "/" + strings.TrimLeft(uri.String, "/"),
			"is_proxy": proxy,
		}
		if status.Valid {
			item["status"] = status.Int64
		}
		if duration.Valid {
			item["duration_ms"] = duration.Float64
		}
		if failed.String != "" {
			item["error"] = failed.String
		}
		if cutBy.String != "" {
			item["cut_by"] = cutBy.String
		}
		if mock {
			item["is_mock"] = true
		}
		if trace.String != "" {
			item["trace_id"] = trace.String
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func getHTTP(ctx context.Context, db *sql.DB, uuid string, maxBody int) (map[string]any, error) {
	var typ, payload string
	var ts float64
	var project sql.NullString
	err := db.QueryRowContext(ctx, `SELECT type, payload, CAST(timestamp AS REAL), project FROM events WHERE uuid = ?`, uuid).
		Scan(&typ, &payload, &ts, &project)
	if err == sql.ErrNoRows || (err == nil && typ != "http-dump") {
		return nil, fmt.Errorf("captured request not found: %s", uuid)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to load request %s: %w", uuid, err)
	}
	var res map[string]any
	if err := json.Unmarshal([]byte(payload), &res); err != nil {
		return nil, fmt.Errorf("failed to parse request %s: %w", uuid, err)
	}
	for _, side := range []string{"request", "response", "mock"} {
		msg, _ := res[side].(map[string]any)
		if msg == nil {
			continue
		}
		body, _ := msg["body"].(string)
		if body != "" {
			delete(msg, "post") // the same data, parsed
		}
		if cut, short := mcptool.Cut(body, maxBody); short {
			msg["body"], msg["body_total_bytes"] = cut, len(body)
		}
	}
	res["uuid"], res["time"], res["project"] = uuid, mcptool.Time(ts), project.String
	return res, nil
}

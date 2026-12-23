package genai

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/buggregator/server/v2/internal/storage"
)

// recordingDriver opens SQLite connections that note every statement they run.
type recordingDriver struct {
	sqlite driver.Driver
	dsn    string
	log    *[]statement
}

type statement struct {
	sql  string
	args []any
}

func (d recordingDriver) Connect(context.Context) (driver.Conn, error) {
	c, err := d.sqlite.Open(d.dsn)
	return recordingConn{c, d.log}, err
}

func (d recordingDriver) Driver() driver.Driver { return d.sqlite }

type recordingConn struct {
	driver.Conn
	log *[]statement
}

func (c recordingConn) note(query string, args []driver.NamedValue) {
	s := statement{sql: query}
	for _, a := range args {
		s.args = append(s.args, a.Value)
	}
	*c.log = append(*c.log, s)
}

func (c recordingConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.note(query, args)
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
}

func (c recordingConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.note(query, args)
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, query, args)
}

// Storing a call and reading chats must not read all calls: each row holds a
// whole conversation, and a store holds the write lock.
func TestQueries_DoNotReadTheWholeTable(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "plan.db")
	db, err := storage.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	migrator := storage.NewMigrator(db)
	if err := migrator.AddFromFS("genai", migrations, "migrations"); err != nil {
		t.Fatal(err)
	}
	if err := migrator.Run(); err != nil {
		t.Fatal(err)
	}

	var log []statement
	recorded := sql.OpenDB(recordingDriver{db.Driver(), dsn, &log})
	recorded.SetMaxOpenConns(1)
	t.Cleanup(func() { recorded.Close() })
	m := New(nil)
	m.db = recorded
	call := func(name string, sec int, answer string, sent ...string) *Call {
		return conversation("conv", with(turnCall(name, sec, answer, sent...), func(c *Call) {
			c.ResponseID, c.RequestModel = "resp-"+name, "gpt-4o"
		}))
	}
	record(t, m,
		call("1", 0, "a B", "u A"),
		call("3", 20, "a F", "u A", "a B", "u C", "a D", "u E"),
		call("2", 10, "a D", "u A", "a B", "u C"),
		failed(call("4", 30, "", "u other")),
		call("5", 40, "a G", "u other", "u again"),
		with(call("6", 50, "a H", "u next"), func(c *Call) { c.Detail.Params = object{"previous_response_id": "resp-5"} }))
	ctx := context.Background()
	for _, q := range []string{"", "project=default", "trace_id=trace-1", "conversation_id=conv"} {
		v, _ := url.ParseQuery(q)
		res, err := listChats(ctx, recorded, v)
		if err != nil || len(res["data"].([]*chatSummary)) != 1 {
			t.Fatalf("chats %s: %v %v", q, res, err)
		}
	}
	ch, err := getChat(ctx, recorded, "nope")
	if err == nil {
		t.Fatal("found", ch)
	}
	res, _ := listChats(ctx, recorded, url.Values{})
	if ch, err = getChat(ctx, recorded, res["data"].([]*chatSummary)[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := getMessages(ctx, recorded, ch, url.Values{}); err != nil {
		t.Fatal(err)
	}
	m.OnEventsDeleted([]string{"e1"})

	seen := 0
	for _, s := range log {
		if !strings.Contains(s.sql, "genai_calls") {
			continue
		}
		seen++
		rows, err := db.Query("EXPLAIN QUERY PLAN "+s.sql, s.args...)
		if err != nil {
			t.Fatalf("%v\n%s", err, s.sql)
		}
		for rows.Next() {
			var id, parent, unused int
			var step string
			if err := rows.Scan(&id, &parent, &unused, &step); err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(step, "SCAN genai_calls") && !strings.Contains(step, "COVERING INDEX") {
				t.Errorf("%s\n%s", step, s.sql)
			}
		}
		rows.Close()
	}
	if seen < 30 {
		t.Errorf("only %d statements seen", seen)
	}
}

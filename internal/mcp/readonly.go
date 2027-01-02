package mcp

import sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

// WriteTools are the tools that change data or drive a debug session:
// a read-only server drops them, so they are neither listed nor callable.
var WriteTools = []string{
	"event_delete",
	"mock_rule_create", "mock_rule_update", "mock_rule_delete",
	"mock_rule_from_request", "mock_import_openapi", "mock_group_delete",
	// Only an import needs these two; mock_openapi_operations downloads a URL.
	"mock_services_list", "mock_openapi_operations",
	"proxy_rule_create", "proxy_rule_update", "proxy_rule_delete", "http_dump_replay",
	"smtp_rule_create", "smtp_rule_update", "smtp_rule_delete",
	"plugin_save", "plugin_switch",
	"xdebug_step", "xdebug_continue", "xdebug_stop", "xdebug_wait",
	"xdebug_breakpoint_set", "xdebug_breakpoint_remove", "xdebug_eval",
}

// ReadTools are the tools a read-only server keeps. Every tool is in one of
// the two lists (a test checks), so a new tool is classified on purpose.
var ReadTools = []string{
	"events_list", "events_facets", "event_get", "sentry_event", "vardump_get", "queue_jobs", "sentry_traces_list", "sentry_trace_get", "traces_list", "traces_wait", "trace_get", "logs_list",
	"service_map_get", "debug_correlate",
	"smtp_list", "smtp_get", "smtp_wait", "smtp_extract",
	"http_list", "http_get", "ray_list", "sms_list",
	"profiler_summary", "profiler_top", "profiler_call_graph",
	"mock_rules_list", "mock_rule_get", "mock_rule_preview", "mock_requests_list", "mock_template_helpers",
	"proxy_rules_list", "http_dump_export",
	"smtp_rules_list",
	"plugins_list", "plugin_get", "plugin_try", "plugin_examples",
	"xdebug_sessions", "xdebug_location", "xdebug_stack", "xdebug_variables", "xdebug_property", "xdebug_breakpoints",
	"genai_calls_list", "genai_call_get", "genai_chats_list", "genai_chat_get", "genai_stats",
	"xdebug_traces", "xdebug_trace_summary", "xdebug_trace_calls", "xdebug_trace_call",
	"mqtt_messages", "mqtt_topics", "mqtt_connections", "mqtt_problems", "mqtt_wait",
	"mcp_problems", "mcp_calls", "mcp_call", "mcp_servers", "mcp_wait",
}

// MakeReadOnly removes the write tools from the server.
func MakeReadOnly(server *sdkmcp.Server) {
	server.RemoveTools(WriteTools...)
}

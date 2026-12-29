-- GitHub webhook «workflow_run»:
-- https://docs.github.com/en/webhooks/webhook-events-and-payloads#workflow_run
local colors = { success = "green", failure = "red", timed_out = "red", cancelled = "gray" }

return {
  name = "github-actions",

  match = function(req)
    return req.headers["x-github-event"] == "workflow_run" and type(req.body.workflow_run) == "table"
  end,

  parse = function(req)
    local run = req.body.workflow_run
    local state = run.conclusion or run.status
    local blocks = {
      { type = "keyvalue", title = "Run", items = {
        { "Repository", req.body.repository.full_name },
        { "Branch", run.head_branch },
        { "Title", run.display_title },
        { "Started", run.created_at },
        { "Finished", run.updated_at },
        { "Page", run.html_url },
      } },
    }
    local commit = run.head_commit
    if commit then
      blocks[#blocks + 1] = { type = "table", title = "Commit", columns = { "Commit", "Author", "Message" },
        rows = { { string.sub(commit.id, 1, 7), commit.author.name, commit.message } } }
    end
    return {
      title = req.body.workflow.name .. " #" .. run.run_number .. ": " .. state,
      labels = { { text = state, color = colors[state] or "yellow" }, run.event },
      blocks = blocks,
    }
  end,
}

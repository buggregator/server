-- GitLab webhooks: pipelines with their jobs, merge requests and issues; any other event by its name.
-- In GitLab: Settings → Webhooks, the URL is this server with any path, like http://buggregator:8000/webhooks/gitlab
-- https://docs.gitlab.com/user/project/integrations/webhook_events/
local colors = {
  success = "green", merged = "green", failed = "red", running = "blue", opened = "blue", pending = "yellow",
}

local function cut(s, limit) -- never in the middle of a letter
  s = tostring(s or "")
  return utf8.len(s) > limit and string.sub(s, 1, utf8.offset(s, limit + 1) - 1) .. "…" or s
end

return {
  api = 1,
  takes = { method = "POST", headers = { ["x-gitlab-event"] = true }, body = { object_kind = true } },

  parse = function(req)
    local event, about = req.body, req.body.object_attributes or {}
    local kind = event.object_kind
    local state = about.status or about.state or event.build_status

    local title = req.headers["x-gitlab-event"]
    if kind == "pipeline" then title = "Pipeline #" .. tostring(about.id) .. ": " .. tostring(state or "?") end
    if kind == "merge_request" then title = "Merge request !" .. tostring(about.iid) .. ": " .. tostring(about.title) end
    if kind == "issue" then title = "Issue #" .. tostring(about.iid) .. ": " .. tostring(about.title) end
    if kind == "build" then title = "Job " .. tostring(event.build_name) .. ": " .. tostring(state or "?") end

    local items = {}
    local function add(key, value)
      if value ~= nil and value ~= "" then items[#items + 1] = { key, cut(value, 1000) } end
    end
    add("Project", event.project and event.project.path_with_namespace or event.project_name)
    add("Branch", about.ref or about.source_branch or event.ref)
    add("Into", about.target_branch)
    add("Author", event.user and event.user.name or event.user_name)
    add("Link", about.url)
    local blocks = { { type = "keyvalue", items = items } }

    if kind == "pipeline" and event.builds then
      local rows = {}
      for i = 1, math.min(#event.builds, 400) do
        local job = event.builds[i]
        rows[i] = { job.stage, job.name, job.status, job.duration and string.format("%.0f s", job.duration) }
      end
      local more = #rows < #event.builds and ": " .. #rows .. " of " .. #event.builds or ""
      blocks[2] = { type = "table", title = "Jobs" .. more, columns = { "Stage", "Job", "Status", "Time" }, rows = rows }
    else
      local ok, all = pcall(json.encode, event)
      blocks[2] = ok and { type = "code", title = "Everything", language = "json", code = cut(all, 100000) }
        or { type = "text", title = "Everything", text = "Too large to show here, the request below has it all." }
    end

    local labels = { "gitlab" }
    if state then labels[2] = { text = cut(state, 90), color = colors[state] or "gray" } end
    return { title = cut(title, 280), labels = labels, blocks = blocks }
  end,
}

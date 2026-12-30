-- What an AI agent did, sent by the agent itself, one card a task.
-- task and result are required; question is what a person must decide.
--   curl -m 2 http://127.0.0.1:8000/agent-report --json '{"agent": "claude", "task": "Fix the refunds", "result": "Rounded once now.", "files": [{"path": "src/Refund.php", "why": "one rounding"}], "checks": [{"command": "vendor/bin/phpunit", "ok": true}], "question": "Correct the old ones too?"}'
-- The rule for CLAUDE.md or AGENTS.md: https://docs.buggregator.dev/plugins/agent-report
local function text(v)
  if v == nil then return "" end
  if type(v) ~= "table" then return tostring(v) end
  local ok, s = pcall(json.encode, v)
  return ok and s or "(too large to show)"
end

local function cut(v, limit) -- never in the middle of a letter
  local s = text(v)
  return utf8.len(s) > limit and string.sub(s, 1, utf8.offset(s, limit + 1) - 1) .. "…" or s
end

-- An agent may send one thing in place of a list of them.
local function list(v)
  if v == nil or v == "" then return {} end
  if type(v) ~= "table" or v[1] == nil and next(v) ~= nil then return { v } end
  return v
end

return {
  api = 1,
  takes = { method = "POST", path = "/agent-report", body = { task = true, result = true } },

  parse = function(req)
    local report = req.body
    local question = cut(report.question, 20000)
    local blocks = { { type = "text", title = "Result", text = cut(report.result, 20000) } }

    local waits = string.find(question, "%S") ~= nil
    if waits then
      blocks[2] = { type = "text", title = "Needs your decision", text = question }
    end

    local function add(title, columns, all, row)
      local rows = {}
      for i = 1, math.min(#all, 200) do rows[i] = row(all[i]) end
      if #rows < #all then title = title .. ": " .. #rows .. " of " .. #all end
      if #rows > 0 then blocks[#blocks + 1] = { type = "table", title = title, columns = columns, rows = rows } end
    end
    add("Changed files", { "File", "Why" }, list(report.files), function(f)
      if type(f) ~= "table" then f = { path = f } end
      return { cut(f.path, 300), cut(f.why, 500) }
    end)

    local broken = false
    local checks = list(report.checks)
    for _, c in ipairs(checks) do broken = broken or type(c) == "table" and c.ok == false end
    add("Checks", { "Command", "Outcome" }, checks, function(c)
      if type(c) ~= "table" then c = { command = c } end
      return { cut(c.command, 500), c.ok == true and "passed" or c.ok == false and "failed" or "not said" }
    end)

    local labels = { waits and { text = "waits for you", color = "yellow" } or { text = "done", color = "green" } }
    labels[2] = report.agent ~= nil and report.agent ~= "" and cut(report.agent, 90) or "agent"
    if broken then labels[3] = { text = "a check failed", color = "red" } end
    return { title = cut(report.task, 280), labels = labels, blocks = blocks }
  end,
}

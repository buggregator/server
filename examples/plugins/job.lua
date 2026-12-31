-- The result of a cron job, a migration or a deploy, one card a run.
-- Only ok is required, true or false. The last part of the path is a name of yours:
--   curl -m 2 http://127.0.0.1:8000/jobs/export --json '{"ok": true, "seconds": 42, "items": {"orders sent": 1211}, "output": "the end of the log"}'
local function text(v)
  if type(v) ~= "table" then return tostring(v) end
  local ok, s = pcall(json.encode, v)
  return ok and s or "(too large to show)"
end

local function cut(s, limit) -- never in the middle of a letter
  return utf8.len(s) > limit and string.sub(s, 1, utf8.offset(s, limit + 1) - 1) .. "…" or s
end

local function duration(v)
  local t = tonumber(v)
  if not t then return cut(text(v), 90) end
  if t < 60 or t > 1e9 then return string.format("%.4g s", t) end
  if t < 3600 then return string.format("%d min %d s", math.floor(t / 60), math.floor(t % 60)) end
  return string.format("%d h %d min", math.floor(t / 3600), math.floor(t % 3600 / 60))
end

return {
  api = 1,
  takes = { method = "POST", path = "/jobs/{name}", body = { ok = true } }, -- true: "ok" is there, also when it is false

  parse = function(req)
    local job, ok = req.body, req.body.ok == true
    local blocks = {}

    if type(job.items) == "table" and next(job.items) ~= nil then
      local rows = {}
      for key, value in pairs(job.items) do rows[#rows + 1] = { tostring(key), text(value) } end
      table.sort(rows, function(a, b) return a[1] < b[1] end)
      local all = #rows
      for i = all, 401, -1 do rows[i] = nil end
      blocks[1] = { type = "keyvalue", title = all > #rows and "The first " .. #rows .. " of " .. all or nil, items = rows }
    end
    local output = job.output ~= nil and text(job.output) or ""
    if output ~= "" then
      -- The end of a log says what went wrong.
      local tail = #output > 20000 and string.gsub(string.sub(output, -20000), "^[\x80-\xBF]+", "") or output
      blocks[#blocks + 1] = { type = "code", title = #tail < #output and "The end of the output" or "Output", code = tail }
    end

    local labels = { { text = ok and "ok" or "failed", color = ok and "green" or "red" }, "job" }
    if job.seconds ~= nil then labels[#labels + 1] = duration(job.seconds) end
    local name, spent = string.match(req.path, "[^/]+$"), tonumber(job.seconds)
    local timed = spent and string.find(name, "%S") and math.abs(spent) < math.huge -- without a time there is no history
    return {
      title = cut(name, 280) .. (ok and ": done" or ": failed"),
      labels = labels,
      series = timed and cut(name, 90) or nil, numbers = timed and { { "seconds", spent } } or nil,
      blocks = blocks,
    }
  end,
}

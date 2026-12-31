-- The summary of a k6 load test, one card a run: did the app keep the limits.
-- k6 sends it by itself from the end of your script; the last part of the path is a name of yours:
--   export function handleSummary(data) { http.post('http://127.0.0.1:8000/k6/shop', JSON.stringify(data), { headers: { 'Content-Type': 'application/json' } }); return {} }
-- A file of k6 run --summary-export has the values in the metric itself, and
-- true for a threshold that was crossed.
local function values(metric) return metric and (metric.values or metric) or {} end

local function kept(threshold)
  if type(threshold) == "table" then return threshold.ok == true end
  return threshold == false
end

local function cut(s, limit) -- never in the middle of a letter
  return utf8.len(s) > limit and string.sub(s, 1, utf8.offset(s, limit + 1) - 1) .. "…" or s
end

return {
  api = 1,
  takes = { method = "POST", path = "/k6/{name}", body = { metrics = true } },

  parse = function(req)
    local metrics = req.body.metrics
    local rows, crossed = {}, 0
    for name, metric in pairs(metrics) do
      for rule, threshold in pairs(metric.thresholds or {}) do
        rows[#rows + 1] = { name, rule, kept(threshold) and "kept" or "crossed" }
        if not kept(threshold) then crossed = crossed + 1 end
      end
    end
    -- What went wrong first.
    table.sort(rows, function(a, b)
      if a[3] ~= b[3] then return a[3] == "crossed" end
      return a[1] < b[1] or a[1] == b[1] and a[2] < b[2]
    end)
    local limits = #rows
    for i = limits, 401, -1 do rows[i] = nil end

    local items = {}
    local function add(key, layout, value)
      if type(value) == "number" then items[#items + 1] = { key, string.format(layout, value) } end
    end
    local requests, times, checks = values(metrics.http_reqs), values(metrics.http_req_duration), values(metrics.checks)
    local failures = values(metrics.http_req_failed)
    local failed, ran = failures.rate or failures.value, req.body.state and req.body.state.testRunDurationMs
    add("Requests", "%.0f", requests.count)
    add("Per second", "%.1f", requests.rate)
    add("Median", "%.1f ms", times.med)
    add("95% faster than", "%.1f ms", times["p(95)"])
    add("Slowest", "%.1f ms", times.max)
    add("Failed", "%.1f %%", failed and failed * 100)
    add("Checks passed", "%.0f", checks.passes)
    add("Checks failed", "%.0f", checks.fails)
    add("Time", "%.1f s", ran and ran / 1000)

    local verdict = limits == 0 and "no limits set" or crossed == 0 and "all limits kept"
      or crossed .. " of " .. limits .. (limits == 1 and " limit" or " limits") .. " crossed"
    -- The history. Failed requests are not called "failed": a run is red by its limits.
    local numbers = {}
    local function keep(key, value)
      if type(value) == "number" then numbers[#numbers + 1] = { key, value } end
    end
    keep("p95", times["p(95)"])
    keep("failed_requests", failed and math.floor(failed * (requests.count or 0) + 0.5))
    keep("requests", requests.count)
    keep("limits_crossed", crossed)
    local name = string.match(req.path, "[^/]+$")
    local blocks = { { type = "keyvalue", items = items } }
    if limits > 0 then
      blocks[2] = { type = "table", title = "Limits", columns = { "Metric", "Limit", "Result" }, rows = rows }
    end
    return {
      title = "k6 " .. cut(name, 200) .. ": " .. verdict,
      labels = {
        limits == 0 and "no limits" or crossed == 0 and { text = "passed", color = "green" } or { text = "failed", color = "red" },
        "load test",
      },
      series = cut(name, 90) .. ": k6", numbers = numbers,
      blocks = blocks,
    }
  end,
}

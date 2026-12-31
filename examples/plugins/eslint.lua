-- ESLint, one card a run.
--   npx eslint -f json . | curl --json @- http://127.0.0.1:8000/reports/eslint
local function cut(s, limit)
  if #s <= limit then return s end
  return string.gsub(string.sub(s, 1, limit), "[\xC0-\xFF]?[\x80-\xBF]*$", "") .. " …"
end

return {
  api = 1,
  takes = { method = "POST", path = "/reports/eslint", body = { ["0.filePath"] = true } },
  parse = function(req)
    local rows, rules, files, errors, warnings = {}, {}, 0, 0, 0
    for _, file in ipairs(req.body) do
      if #file.messages > 0 then files = files + 1 end
      for _, m in ipairs(file.messages) do
        local bad = m.severity == 2
        if bad then errors = errors + 1 else warnings = warnings + 1 end
        local rule = m.ruleId or "syntax"
        rules[rule] = (rules[rule] or 0) + 1
        if #rows < 400 then
          rows[#rows + 1] = { file.filePath .. ":" .. (m.line or ""), bad and "error" or "warning", cut(m.message, 500), rule }
        end
      end
    end
    local all = errors + warnings
    local numbers = { { "problems", all }, { "errors", errors }, { "warnings", warnings }, { "files", files } }
    if all == 0 then
      return { title = "ESLint: no problems", labels = { { text = "clean", color = "green" }, "linter" }, series = "ESLint", numbers = numbers }
    end
    local kinds = {}
    for rule, n in pairs(rules) do kinds[#kinds + 1] = { n, rule } end
    table.sort(kinds, function(a, b) return a[1] > b[1] or a[1] == b[1] and a[2] < b[2] end)
    local labels = {}
    if errors > 0 then labels[1] = { text = errors .. " error", color = "red" } end
    if warnings > 0 then labels[#labels + 1] = { text = warnings .. " warning", color = "yellow" } end
    labels[#labels + 1] = "linter"
    return {
      title = "ESLint: " .. all .. (all == 1 and " problem in " or " problems in ") .. files .. (files == 1 and " file" or " files"),
      labels = labels, series = "ESLint", numbers = numbers,
      blocks = {
        { type = "table", title = "By kind", columns = { "Count", "Rule" }, rows = kinds },
        { type = "table", title = "Problems: " .. #rows .. " of " .. all, columns = { "Place", "Level", "Message", "Rule" }, rows = rows },
      },
    }
  end,
}

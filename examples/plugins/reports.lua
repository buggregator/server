-- Reports of tests and linters, one card a run.
-- Formats: JUnit XML, TeamCity (tests), Checkstyle XML, SARIF (linters).
-- Over HTTP, the last part of the path is a name of yours:
--   curl --data-binary @junit.xml http://127.0.0.1:8000/reports/shop
--   vendor/bin/phpstan analyse src --no-progress --error-format=checkstyle | curl --data-binary @- http://127.0.0.1:8000/reports/shop
-- Over the port, PHPUnit sends by itself:
--   vendor/bin/phpunit --log-junit socket://127.0.0.1:4010
-- It exits with 1 when nobody listens there, so not in CI.
-- In Docker publish the port too: docker run -p 4010:4010 …

local find, sub, match, format = string.find, string.sub, string.match, string.format

local function cut(s, limit)
  s = s or ""
  if #s <= limit then return s end
  return string.gsub(sub(s, 1, limit), "[\xC0-\xFF]?[\x80-\xBF]*$", "") .. " …"
end

local function seconds(t)
  if t < 1 then return format("%d ms", math.floor(t * 1000 + 0.5)) end
  if t < 60 then return format("%.2f s", t) end
  return format("%d min %d s", math.floor(t / 60), math.floor(t % 60))
end

local function count(n, one, many) return n .. " " .. (n == 1 and one or many) end

---------------------------------------------------------------- tests

-- The name of a run is that of its only suite; with Unit beside Feature it has
-- none. A suite named by a file or by PHPUnit itself only holds others.
-- suite: { name, suites = { suite, … }, tests = it has some of its own }
local function runName(suite)
  local name = suite.name or ""
  if name ~= "" and name ~= "CLI Arguments" and not find(name, "[/\\]") then return name end
  if #suite.suites == 1 and not suite.tests then return runName(suite.suites[1]) end
end

-- run.tests: { name, where, time, result = "passed" | "failed" | "error" | "skipped", details }
local function junit(root)
  local run = { tests = {} }
  local function suite(e)
    local this = { name = e.attributes.name, time = tonumber(e.attributes.time), suites = {} }
    for _, child in ipairs(e.children) do
      if child.name == "testsuite" then
        this.suites[#this.suites + 1] = suite(child)
      elseif child.name == "testcase" then
        local c = child.attributes
        local class = c.class or c.classname
        local test = {
          name = (class and class .. "::" or "") .. (c.name or "?"),
          where = c.file and c.file .. (c.line and ":" .. c.line or "") or "",
          time = tonumber(c.time) or 0, result = "passed",
        }
        for _, r in ipairs(child.children) do
          if r.name == "failure" or r.name == "error" or r.name == "skipped" then
            test.result = r.name == "failure" and "failed" or r.name
            local text, start = r.text, test.name .. "\n"
            -- PHPUnit repeats the name of the test in the first line.
            if sub(text, 1, #start) == start then text = sub(text, #start + 1) end
            local message = r.attributes.message
            test.details = message and not find(text, message, 1, true) and message .. "\n" .. text or text
          end
        end
        run.tests[#run.tests + 1], this.tests = test, true
      end
    end
    if not this.time and not this.tests and #this.suites > 0 then
      this.time = 0
      for _, s in ipairs(this.suites) do this.time = this.time and s.time and this.time + s.time end
    end
    return this
  end
  local top = suite(root)
  run.name, run.time = runName(top), top.time
  return run
end

local function teamcity(bytes)
  local run, open = { tests = {} }, {}
  local special = { n = "\n", r = "\r", ["["] = "[", ["]"] = "]" }
  local stack = { { suites = {} } }
  for line in string.gmatch(bytes, "[^\r\n]+") do
    local kind, rest = match(line, "^%s*##teamcity%[(%a+)(.*)%]%s*$")
    if kind then
      rest = string.gsub(string.gsub(rest, "||", "\1"), "|'", "\2")
      local a = {}
      for key, value in string.gmatch(rest, "(%w+)='([^']*)'") do
        value = string.gsub(value, "|([nr%[%]])", special)
        a[key] = string.gsub(string.gsub(value, "\2", "'"), "\1", "|")
      end
      local test = open[a.name]
      if kind == "testSuiteStarted" then
        local suite, inside = { name = a.name, suites = {} }, stack[#stack].suites
        inside[#inside + 1], stack[#stack + 1] = suite, suite
      elseif kind == "testSuiteFinished" then
        if #stack > 1 then stack[#stack] = nil end
      elseif kind == "testStarted" then
        local file, name = match(a.locationHint or "", "^php_qn://(.-)::\\?(.*)$")
        test = { name = name or a.name, where = file or "", time = 0, result = "passed" }
        open[a.name], stack[#stack].tests = test, true
        run.tests[#run.tests + 1] = test
      elseif test and kind == "testFailed" then
        test.result, test.details = "failed", (a.message or "") .. "\n\n" .. (a.details or "")
      elseif test and kind == "testIgnored" then
        test.result, test.details = "skipped", a.message
      elseif test and kind == "testFinished" then
        test.time = (tonumber(a.duration) or 0) / 1000
        open[a.name] = nil
      end
    end
  end
  if #stack > 1 then error("the report is not whole: the run did not end") end
  run.name = runName(stack[1])
  return run
end

local function testCard(run)
  local bad, skipped, sum = {}, {}, 0
  for _, t in ipairs(run.tests) do
    sum = sum + t.time
    if t.result == "failed" or t.result == "error" then bad[#bad + 1] = t end
    if t.result == "skipped" then skipped[#skipped + 1] = t end
  end
  local all = #run.tests
  local passed, time = all - #bad - #skipped, seconds(run.time or sum)
  local title = all == 0 and "no tests ran"
    or #bad > 0 and format("%d of %s failed", #bad, count(all, "test", "tests"))
    or count(passed, "test", "tests") .. " passed"

  local blocks = {}
  local function add(b) blocks[#blocks + 1] = b end
  add { type = "keyvalue", items = {
    { "Tests", all }, { "Passed", passed }, { "Failed", #bad }, { "Skipped", #skipped }, { "Time", time },
  } }

  for i = 1, math.min(#bad, 20) do
    add { type = "code", title = cut(bad[i].name, 200), code = cut(bad[i].details, 8000) }
  end
  if #bad > 20 then
    local rows = {}
    for i = 21, math.min(#bad, 420) do
      rows[#rows + 1] = { cut(bad[i].name, 200), bad[i].where, cut(match(bad[i].details or "", "^[^\n]*"), 200) }
    end
    add { type = "table", title = "More failures: " .. #rows .. " of " .. #bad - 20, columns = { "Test", "File", "Message" }, rows = rows }
  end

  local slow = {}
  for _, t in ipairs(run.tests) do
    if t.time >= 0.01 and (#slow < 10 or t.time > slow[#slow].time) then
      if #slow == 10 then slow[10] = nil end
      local at = #slow + 1
      while at > 1 and slow[at - 1].time < t.time do slow[at], at = slow[at - 1], at - 1 end
      slow[at] = t
    end
  end
  if #slow > 0 then
    local rows = {}
    for i, t in ipairs(slow) do rows[i] = { seconds(t.time), cut(t.name, 200), t.where } end
    add { type = "table", title = "Slowest tests", columns = { "Time", "Test", "File" }, rows = rows }
  end
  if #skipped > 0 then
    local rows = {}
    for i = 1, math.min(#skipped, 100) do
      rows[i] = { cut(skipped[i].name, 200), skipped[i].where, cut(skipped[i].details, 200) }
    end
    add { type = "table", title = "Skipped: " .. #rows .. " of " .. #skipped, columns = { "Test", "File", "Reason" }, rows = rows }
  end

  local labels = { { text = #bad > 0 and "failed" or all == 0 and "no tests" or "passed", color = #bad > 0 and "red" or all == 0 and "yellow" or "green" }, "tests", time }
  if #skipped > 0 then labels[#labels + 1] = { text = #skipped .. " skipped", color = "yellow" } end
  return {
    title = cut((run.name and run.name .. ": " or "") .. title, 250), labels = labels, blocks = blocks,
  }
end

---------------------------------------------------------------- linters

-- report.problems: { file, line, level, message, rule }
local function checkstyle(root)
  local report = { problems = {} }
  for _, file in ipairs(root.children) do
    for _, e in ipairs(file.children) do
      local a = e.attributes
      report.problems[#report.problems + 1] =
        { file = file.attributes.name or "", line = a.line or "", level = a.severity or "error", message = a.message or "", rule = a.source or "" }
    end
  end
  -- Checkstyle XML does not name its tool; the look of a rule does.
  local rule = report.problems[1] and report.problems[1].rule or ""
  report.tool = match(rule, "^%u%w+%.%u%w+%.%u") and "PHP_CodeSniffer" or match(rule, "^%l%w+%.%l%w+$") and "PHPStan" or "Linter"
  if rule == "" then -- a clean run: PHPStan gives no version, PHP_CodeSniffer its own
    local version = root.attributes.version
    report.tool = not version and "PHPStan" or match(version, "^%d+%.%d+%.%d+$") and "PHP_CodeSniffer" or "Linter"
  end
  return report
end

local function sarif(data)
  local report = { problems = {} }
  for _, run in ipairs(data.runs) do
    report.tool = report.tool or run.tool and run.tool.driver and run.tool.driver.name
    for _, r in ipairs(run.results or {}) do
      local place = r.locations and r.locations[1] and r.locations[1].physicalLocation or {}
      report.problems[#report.problems + 1] = {
        file = place.artifactLocation and place.artifactLocation.uri or "", line = place.region and place.region.startLine or "",
        level = r.level or "warning", message = r.message and r.message.text or "", rule = r.ruleId or "",
      }
    end
  end
  return report
end

local function lintCard(report)
  local problems, files, rules, levels = report.problems, {}, {}, {}
  local fileCount = 0
  for _, p in ipairs(problems) do
    if not files[p.file] then files[p.file], fileCount = true, fileCount + 1 end
    rules[p.rule] = (rules[p.rule] or 0) + 1
    levels[p.level] = (levels[p.level] or 0) + 1
  end
  local tool = report.tool or "Linter"
  if #problems == 0 then
    return { title = tool .. ": no problems", labels = { { text = "clean", color = "green" }, "linter" } }
  end
  local labels = { }
  for _, level in ipairs({ "error", "warning", "info", "note" }) do
    if levels[level] then
      labels[#labels + 1] = { text = levels[level] .. " " .. level, color = level == "error" and "red" or level == "warning" and "yellow" or "blue" }
    end
  end
  labels[#labels + 1] = "linter"

  local kinds, rows = {}, {}
  for rule, n in pairs(rules) do kinds[#kinds + 1] = { n, cut(rule, 200) } end
  table.sort(kinds, function(a, b) return a[1] > b[1] or a[1] == b[1] and a[2] < b[2] end)
  for i = #kinds, 51, -1 do kinds[i] = nil end
  for i = 1, math.min(#problems, 400) do
    local p = problems[i]
    rows[i] = { p.file .. ":" .. p.line, p.level, cut(p.message, 500), cut(p.rule, 200) }
  end
  return {
    title = cut(format("%s: %s in %s", tool, count(#problems, "problem", "problems"), count(fileCount, "file", "files")), 250),
    labels = labels,
    blocks = {
      { type = "table", title = "By kind", columns = { "Count", "Rule" }, rows = kinds },
      { type = "table", title = "Problems: " .. #rows .. " of " .. #problems, columns = { "Place", "Level", "Message", "Rule" }, rows = rows },
    },
  }
end

-- data: decoded XML or JSON.
local function report(data)
  if data.name == "testsuites" or data.name == "testsuite" then return testCard(junit(data)) end
  if data.name == "checkstyle" then return lintCard(checkstyle(data)) end
  if data.runs then return lintCard(sarif(data)) end
  error("not a report this plugin knows" .. (data.name and ": <" .. tostring(data.name) .. ">" or ""))
end

return {
  api = 1,
  listen = { port = 4010, message = "close" },
  takes = { method = "POST", path = "/reports/{name}", format = "any" },

  parse = function(input)
    if input.body then
      local card = report(input.body)
      card.labels[#card.labels + 1] = cut(match(input.path, "[^/]+$"), 90)
      return card
    end
    local bytes = input.bytes
    if not find(bytes, "%S") then return nil end
    if find(bytes, "^%s*##teamcity%[") or find(bytes, "\n##teamcity[", 1, true) then return testCard(teamcity(bytes)) end
    local data, problem = (find(bytes, "^[\xEF\xBB\xBF%s]*<") and xml or json).decode(bytes)
    if data == nil then error("the report is not readable or not whole: " .. problem) end
    return report(data)
  end,
}

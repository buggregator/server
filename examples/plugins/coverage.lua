-- Test coverage, Cobertura XML: the least covered files first, with the lines no test ran.
-- pytest-cov, PHPUnit, Vitest, coverlet and others write it. The last part of the path is a name of yours:
--   curl --data-binary @coverage.xml http://127.0.0.1:8000/coverage/shop
local function percent(rate)
  local p = math.floor(rate * 1000 + 0.5) / 10
  return p == 100 and rate < 1 and 99.9 or p -- 100 only when it is all
end

local function cut(s, limit) -- never in the middle of a letter
  return utf8.len(s) > limit and string.sub(s, 1, utf8.offset(s, limit + 1) - 1) .. "…" or s
end

local function show(p) return string.format("%g %%", p) end

-- { 3, 4, 5, 9 } becomes "3-5, 9"
local function ranges(lines)
  local out, from = {}, nil
  for i, n in ipairs(lines) do
    from = from or n
    if lines[i + 1] ~= n + 1 then
      if #out == 60 then return table.concat(out, ", ") .. " …" end
      out[#out + 1] = from == n and tostring(n) or from .. "-" .. n
      from = nil
    end
  end
  return table.concat(out, ", ")
end

return {
  api = 1,
  takes = { format = "xml", method = "POST", path = "/coverage/{name}", body = { name = "coverage" } },

  parse = function(req)
    -- A file may hold several classes, and a method repeats the lines of its class: count each once.
    local files = {}
    local function walk(element, file)
      local lines = file and files[file]
      for _, e in ipairs(element.children) do
        if e.name == "line" then
          local n = tonumber(e.attributes.number)
          if n and file then
            if not lines then
              lines = {}
              files[file] = lines
            end
            local hits = tonumber(e.attributes.hits) or 0
            if hits >= (lines[n] or 0) then lines[n] = hits end
          end
        elseif e.name == "class" then
          walk(e, e.attributes.filename or e.attributes.name)
        else
          walk(e, file)
          lines = file and files[file]
        end
      end
    end
    walk(req.body)

    local rows, all, ran = {}, 0, 0
    for file, lines in pairs(files) do
      local count, missed = 0, {}
      for n, hits in pairs(lines) do
        count = count + 1
        if hits == 0 then missed[#missed + 1] = n end
      end
      if count > 0 then
        table.sort(missed)
        rows[#rows + 1] = { file, percent((count - #missed) / count), missed }
        all, ran = all + count, ran + count - #missed
      end
    end
    local name = cut(string.match(req.path, "[^/]+$"), 200)
    if all == 0 then
      return { title = "Coverage " .. name .. ": no lines in the report", labels = { { text = "no lines", color = "yellow" }, "coverage" } }
    end
    table.sort(rows, function(a, b) return a[2] < b[2] or a[2] == b[2] and a[1] < b[1] end)
    local count = #rows
    for i = count, 301, -1 do rows[i] = nil end
    for _, row in ipairs(rows) do row[2], row[3] = show(row[2]), ranges(row[3]) end

    local total = percent(tonumber(req.body.attributes["line-rate"]) or ran / all)
    return {
      title = "Coverage " .. name .. ": " .. show(total),
      labels = { { text = show(total), color = total >= 80 and "green" or total >= 50 and "yellow" or "red" }, "coverage" },
      series = cut(name, 80) .. ": Coverage", numbers = { { "percent", total } },
      blocks = { {
        type = "table", title = "Least covered first: " .. #rows .. " of " .. count .. (count == 1 and " file" or " files"),
        columns = { "File", "Lines", "Not run" }, rows = rows,
      } },
    }
  end,
}

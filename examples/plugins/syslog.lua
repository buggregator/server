-- Syslog over TCP, one RFC 5424 message a line
-- https://www.rfc-editor.org/rfc/rfc5424
--   logger --server localhost --port 5140 --tcp --tag shop --priority user.err 'payment failed'
-- In Docker publish the port too: docker run -p 5140:5140 …
local severities = {
  [0] = { "emergency", "red" }, { "alert", "red" }, { "critical", "red" }, { "error", "red" },
  { "warning", "yellow" }, { "notice", "blue" }, { "info", "blue" }, { "debug", "gray" },
}
local facilities = {
  [0] = "kern", "user", "mail", "daemon", "auth", "syslog", "lpr", "news", "uucp", "cron", "authpriv", "ftp",
  "ntp", "audit", "alert", "clock", "local0", "local1", "local2", "local3", "local4", "local5", "local6", "local7",
}

return {
  api = 1,
  listen = { port = 5140, message = "line" },

  parse = function(msg)
    if msg.bytes == "" then return nil end
    local pri, time, host, app, pid, id, rest =
      string.match(msg.bytes, "^<(%d+)>1 (%S+) (%S+) (%S+) (%S+) (%S+) (.*)$")
    if not pri then error("not an RFC 5424 message") end
    pri = math.tointeger(tonumber(pri))

    -- Structured data: "-", or [id name="value" …] one after another.
    local data = {}
    if string.sub(rest, 1, 1) == "-" then
      rest = string.sub(rest, 3)
    else
      while string.sub(rest, 1, 1) == "[" do
        local at = 2
        while string.sub(rest, at, at) ~= "]" do
          local quote = string.find(rest, '["%]]', at)
          if not quote then error("the structured data does not end") end
          if string.sub(rest, quote, quote) == "]" then
            at = quote
          else
            local stop = quote + 1
            while string.sub(rest, stop, stop) ~= '"' do
              if stop > #rest then error("the structured data does not end") end
              stop = stop + (string.sub(rest, stop, stop) == "\\" and 2 or 1)
            end
            local name = string.match(string.sub(rest, at, quote - 1), "(%S+)=$")
            data[#data + 1] = { name, string.sub(rest, quote + 1, stop - 1) }
            at = stop + 1
          end
        end
        rest = string.sub(rest, at + 1)
      end
      rest = string.gsub(rest, "^ ", "")
    end

    local severity = severities[pri % 8]
    local text = string.gsub(rest, "^\xEF\xBB\xBF", "")
    local blocks = {
      { type = "text", text = text },
      { type = "keyvalue", items = {
        { "Host", host }, { "App", app }, { "Process", pid }, { "Message id", id },
        { "Facility", facilities[pri // 8] or pri // 8 }, { "Time", time },
      } },
    }
    if #data > 0 then
      blocks[#blocks + 1] = { type = "keyvalue", title = "Structured data", items = data }
    end
    return {
      title = utf8.len(text) and utf8.len(text) <= 200 and text ~= "" and text or app,
      labels = { { text = severity[1], color = severity[2] }, app },
      blocks = blocks,
    }
  end,
}

-- A small Redis: shows each command and answers PING, SET, GET and DEL.
-- What is set lives as long as the connection.
--   printf 'PING\nSET name Ada\nGET name\n' | redis-cli -p 6390
-- In Docker publish the port too: docker run -p 6390:6390 …
-- Protocol: https://redis.io/docs/latest/develop/reference/protocol-spec/

-- A command is "*<count>\r\n", then for each word "$<length>\r\n<bytes>\r\n".
-- Gives the words and the length of the command, or nil when it is not whole.
local function read(bytes)
  local _, at, count = string.find(bytes, "^%*(%d+)\r\n")
  if not at then
    if #bytes > 20 or not string.find(bytes, "^%*%d*\r?$") then error("not a Redis command") end
    return nil
  end
  local words = {}
  for i = 1, tonumber(count) do
    local line = string.find(bytes, "\r\n", at + 1, true)
    if not line then return nil end
    local length = string.match(string.sub(bytes, at + 1, line - 1), "^%$(%d+)$")
    if not length then error("not a Redis command") end
    local first, last = line + 2, line + 1 + math.tointeger(tonumber(length))
    if #bytes < last + 2 then return nil end
    words[i] = string.sub(bytes, first, last)
    at = last + 2
  end
  return words, at
end

local function bulk(value)
  if value == nil then return "$-1\r\n" end
  return "$" .. #value .. "\r\n" .. value .. "\r\n"
end

return {
  api = 1,
  listen = {
    port = 6390,
    message = function(bytes)
      local words, length = read(bytes)
      return words and length
    end,
  },

  parse = function(msg)
    local words = read(msg.bytes)
    local name = string.upper(words[1] or "")
    local store = msg.state or {}
    local reply

    if name == "PING" then
      reply = words[2] and bulk(words[2]) or "+PONG\r\n"
    elseif name == "SET" and #words >= 3 then
      store[words[2]] = words[3]
      reply = "+OK\r\n"
    elseif name == "GET" and #words == 2 then
      reply = bulk(store[words[2]])
    elseif name == "DEL" and #words == 2 then
      reply = store[words[2]] and ":1\r\n" or ":0\r\n"
      store[words[2]] = nil
    else
      reply = "-ERR this small Redis does not know " .. string.gsub(name, "%c", " ") .. " with " .. (#words - 1) .. " arguments\r\n"
    end

    local rows = {}
    for i = 2, math.min(#words, 500) do rows[#rows + 1] = { i - 1, #words[i], words[i] } end
    local failed = string.sub(reply, 1, 1) == "-"
    local blocks = {}
    if #rows > 0 then
      blocks[1] = { type = "table", title = "Arguments", columns = { "#", "Bytes", "Value" }, rows = rows }
    end
    blocks[#blocks + 1] = { type = "code", title = "Reply", code = reply }
    return {
      title = name .. (words[2] and #words[2] <= 100 and " " .. words[2] or ""),
      labels = { { text = failed and "error" or "ok", color = failed and "red" or "green" }, "command " .. msg.number },
      blocks = blocks,
      reply = reply,
      state = store,
    }
  end,
}

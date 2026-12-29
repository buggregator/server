-- Stands in for Redis with answers told in advance: each command is a card.
-- Point the application at port 6391. All its connections get the same answers.
-- SET, SETEX, DEL and EXPIRE are answered and change nothing; a command that is
-- not in the list below gets an error. For those run a real Redis.
--   redis-cli -p 6391 GET product:7:name
-- In Docker publish the port too: docker run -p 6391:6391 …
-- Protocol: https://redis.io/docs/latest/develop/reference/protocol-spec/

-- Text or a number is a plain key, a table is a hash. Other keys do not exist.
-- Laravel's cache reads text as PHP serialize() writes it: 's:8:"Blue mug";'.
local answers = {
  ["product:7:name"] = "Blue mug",
  ["product:7:stock"] = 3,
  ["session:abc"] = 42,
  ["user:42"] = { name = "Ada", city = "London" },
}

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

local OK, NONE = "+OK\r\n", "$-1\r\n"
local WRONG = "-WRONGTYPE Operation against a key holding the wrong kind of value\r\n"

local function bulk(value)
  if value == nil then return NONE end
  value = tostring(value)
  return "$" .. #value .. "\r\n" .. value .. "\r\n"
end

local function array(parts) return "*" .. #parts .. "\r\n" .. table.concat(parts) end

local function count(words)
  local n = 0
  for i = 2, #words do
    if answers[words[i]] ~= nil then n = n + 1 end
  end
  return ":" .. n .. "\r\n"
end

-- Each gets the words of the command and returns the reply.
local commands = {
  -- What clients send by themselves when they connect. "HELLO 3" is refused:
  -- predis and phpredis then stay with version 2 of the protocol.
  HELLO = function(words)
    if words[2] and words[2] ~= "2" then return "-NOPROTO unsupported protocol version\r\n" end
    return array({ bulk("server"), bulk("redis"), bulk("version"), bulk("7.2.0"), bulk("proto"), ":2\r\n" })
  end,
  AUTH = function() return OK end,
  CLIENT = function() return OK end,
  SELECT = function() return OK end,
  PING = function(words) return words[2] and bulk(words[2]) or "+PONG\r\n" end,
  QUIT = function() return OK end,

  GET = function(words)
    local value = answers[words[2]]
    return type(value) == "table" and WRONG or bulk(value)
  end,
  MGET = function(words)
    local parts = {}
    for i = 2, #words do
      local value = answers[words[i]]
      parts[i - 1] = type(value) == "table" and NONE or bulk(value)
    end
    return array(parts)
  end,
  HGET = function(words)
    local value = answers[words[2]]
    if value == nil then return NONE end
    return type(value) == "table" and bulk(value[words[3]]) or WRONG
  end,
  HGETALL = function(words)
    local value, names, parts = answers[words[2]] or {}, {}, {}
    if type(value) ~= "table" then return WRONG end
    for name in pairs(value) do names[#names + 1] = name end
    table.sort(names)
    for _, name in ipairs(names) do
      parts[#parts + 1] = bulk(name)
      parts[#parts + 1] = bulk(value[name])
    end
    return array(parts)
  end,
  EXISTS = count,

  -- Writes: nothing is kept.
  SET = function() return OK end,
  SETEX = function() return OK end,
  DEL = count,
  EXPIRE = function(words) return answers[words[2]] ~= nil and ":1\r\n" or ":0\r\n" end,
}

return {
  api = 1,
  listen = {
    port = 6391,
    message = function(bytes)
      local words, length = read(bytes)
      return words and length
    end,
  },

  parse = function(msg)
    local words = read(msg.bytes)
    local name = string.upper(words[1] or "")
    local command = commands[name]
    local reply = command and command(words)
      or "-ERR no answer for " .. string.gsub(name, "%c", " ") .. " in this stand-in for Redis\r\n"

    local label = { text = "ok", color = "green" }
    if string.sub(reply, 1, 1) == "-" then
      label = { text = "error", color = "red" }
    elseif reply == NONE then
      label = { text = "no such key", color = "yellow" }
    end
    local rows = {} -- the beginning of each word: a card has room for 512 KB
    for i = 2, math.min(#words, 500) do rows[i - 1] = { i - 1, string.sub(words[i], 1, 500) } end
    local blocks = { { type = "code", title = "Reply", code = reply } }
    if #rows > 0 then
      table.insert(blocks, 1, { type = "table", title = "Arguments", columns = { "#", "Value" }, rows = rows })
    end
    return {
      title = name .. (words[2] and #words[2] <= 100 and " " .. words[2] or ""),
      labels = { label, "client " .. msg.remote },
      blocks = blocks,
      reply = reply,
      close = name == "QUIT",
    }
  end,
}

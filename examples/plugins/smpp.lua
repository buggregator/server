-- Stands in for an SMS provider's SMPP 3.4 gateway: each SMS is a card with its
-- text readable. Nothing is sent. Any login is accepted; delivery receipts do
-- not come. A long SMS is a card for each part, as the client sends it.
-- Point the application's SMPP client at port 2775.
-- In Docker publish the port too: docker run -p 2775:2775 …
-- Protocol: https://smpp.org/SMPP_v3_4_Issue1_2.pdf

-- Numbers the gateway refuses, digits only.
local refused = { ["4500000000"] = true }

-- GSM 03.38, the usual alphabet of an SMS, from code 0 on; then what follows
-- the escape code 27.
local gsm = {}
for _, code in utf8.codes("@£$¥èéùìòÇ\nØø\rÅåΔ_ΦΓΛΩΠΨΣΘΞ\27ÆæßÉ !\"#¤%&'()*+,-./0123456789:;<=>?"
  .. "¡ABCDEFGHIJKLMNOPQRSTUVWXYZÄÖÑÜ§¿abcdefghijklmnopqrstuvwxyzäöñüà") do
  gsm[#gsm + 1] = utf8.char(code)
end
local escaped = {
  [10] = "\f", [20] = "^", [40] = "{", [41] = "}", [47] = "\\",
  [60] = "[", [61] = "~", [62] = "]", [64] = "|", [101] = "€",
}

local function fromGSM(bytes)
  local out, escape = {}, false
  for i = 1, #bytes do
    local code = string.byte(bytes, i)
    if code == 27 and not escape then
      escape = true
    else
      out[#out + 1] = escape and escaped[code] or gsm[code + 1] or "?"
      escape = false
    end
  end
  return table.concat(out)
end

local function fromLatin1(bytes)
  return (string.gsub(bytes, "[\128-\255]", function(c) return utf8.char(string.byte(c)) end))
end

local function fromUTF16(bytes)
  local out, high = {}, nil
  for i = 1, #bytes - 1, 2 do
    local unit = string.unpack(">I2", bytes, i)
    if unit >= 0xD800 and unit < 0xDC00 then
      high = unit
    elseif unit >= 0xDC00 and unit < 0xE000 then
      out[#out + 1] = high and utf8.char(0x10000 + (high - 0xD800) * 0x400 + unit - 0xDC00) or "?"
      high = nil
    else
      out[#out + 1] = utf8.char(unit)
    end
  end
  return table.concat(out)
end

local function hex(bytes)
  return (string.gsub(bytes, ".", function(c) return string.format("%02x ", string.byte(c)) end))
end

local alphabets = {
  [0] = { "GSM 03.38", fromGSM }, [1] = { "ASCII", fromLatin1 }, [3] = { "Latin 1", fromLatin1 }, [8] = { "UCS-2", fromUTF16 },
  [0x10] = { "GSM 03.38, flash", fromGSM }, [0x18] = { "UCS-2, flash", fromUTF16 },
}

-- Optional fields: a tag, a length and the value, up to the end of the message.
-- nil when they do not end where the message does.
local function readTags(bytes, at)
  local tags = {}
  while at <= #bytes do
    if at + 3 > #bytes then return nil end
    local tag, length = string.unpack(">I2I2", bytes, at)
    if at + 3 + length > #bytes then return nil end
    tags[tag] = string.sub(bytes, at + 4, at + 3 + length)
    at = at + 4 + length
  end
  return tags
end

local function readSMS(bytes)
  local _, sender, number, class, coding, length, at
  _, _, _, sender, _, _, number, class, _, _, _, _, _, _, coding, _, length, at =
    string.unpack(">zBBzBBzBBBzzBBBBB", bytes, 17)
  local text = string.sub(bytes, at, at + length - 1)
  at = at + length
  -- Some clients end the text with a zero byte that its length does not count.
  local tags = readTags(bytes, at) or readTags(bytes, at + 1) or {}
  if length == 0 then text = tags[0x0424] or "" end

  -- Which part of a long SMS: in the optional fields, or in a header of 6 or 7
  -- bytes before the text.
  local part, parts
  if tags[0x020E] and tags[0x020F] then
    part, parts = string.byte(tags[0x020F]), string.byte(tags[0x020E])
  end
  if class & 0x40 ~= 0 and #text > 0 then
    local header = string.sub(text, 2, 1 + string.byte(text))
    text = string.sub(text, 2 + #header)
    if string.match(header, "^\0\3...$") or string.match(header, "^\8\4....$") then
      parts, part = string.byte(header, -2, -1)
    end
  end
  return sender, number, text, coding, part, parts
end

return {
  api = 1,
  -- A message starts with its length, which counts these 4 bytes too.
  listen = { port = 2775, message = { length = 4, add = -4 } },

  parse = function(msg)
    local _, command, _, sequence = string.unpack(">I4I4I4I4", msg.bytes)
    -- The answer to a command has its number with the first bit set.
    local function answer(status, body)
      return string.pack(">I4I4I4I4", 16 + #body, command | 0x80000000, status, sequence) .. body
    end

    if command == 1 or command == 2 or command == 9 then -- bind: the login
      return { card = false, reply = answer(0, "buggregator\0") }
    elseif command == 0x15 then -- enquire_link: a ping
      return { card = false, reply = answer(0, "") }
    elseif command == 6 then -- unbind: the goodbye
      return { card = false, reply = answer(0, ""), close = true }
    elseif command & 0x80000000 ~= 0 then -- the client's answer
      return nil
    elseif command ~= 4 then
      return {
        title = string.format("Unknown command 0x%08x", command),
        labels = { { text = "refused", color = "red" } },
        reply = string.pack(">I4I4I4I4", 16, 0x80000000, 3, sequence), -- invalid command
      }
    end

    local sender, number, text, coding, part, parts = readSMS(msg.bytes)
    local alphabet = alphabets[coding] or { "data coding " .. coding .. ", shown as hex", hex }
    local id = string.format("%08x", math.random(0, 0x7FFFFFFF))
    local bad = refused[string.gsub(number, "%D", "")]
    local labels = { bad and { text = "refused", color = "red" } or { text = "accepted", color = "green" } }
    if part and parts then labels[2] = "part " .. part .. " of " .. parts end
    return {
      title = "SMS to " .. number,
      labels = labels,
      blocks = {
        { type = "text", text = alphabet[2](text) },
        { type = "keyvalue", items = {
          { "From", sender }, { "To", number }, { "Alphabet", alphabet[1] },
          bad and { "Error", "11, invalid destination address" } or { "Message id", id },
        } },
      },
      reply = bad and answer(11, "") or answer(0, id .. "\0"),
    }
  end,
}

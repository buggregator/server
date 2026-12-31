A plugin is one Lua file that returns a table:

return {
  api = 1,                                      -- required
  takes = {                                     -- checked before Lua runs; every key given must hold
    format  = "json",                           -- the default; "xml", or "any" for both
    method  = "POST",
    path    = "/webhooks/{name}",               -- exact segments, {name} for one segment, a trailing * for the rest
    headers = { ["stripe-signature"] = true },  -- true: is there; or the exact text
    body    = { object = "event", ["data.object.id"] = true },  -- path in the JSON (a.b, items.0.id): true: is there and not null; or the exact text, number or false
  },
  match = function(req) return req.body.type ~= "ping" end,  -- optional, for what takes cannot say
  parse = function(req)                         -- required
    return { title = req.body.type, labels = { { text = "live", color = "green" } }, blocks = {} }
  end,
}

takes (at least one key), match, or both. Prefer takes: it costs nothing for other requests.
req: method, path, query, headers (small-letter names), project, body (the decoded JSON; null is nil, a whole number over 64 bits is text; of XML the root element as xml.decode gives it, and takes.body looks into it the same way: { name = "testsuites" }).
Helpers: string, table, math, utf8, json.encode(value) (indented, keys sorted), json.decode(text) (the value, or nil and a message), xml.decode(text) (the root element, or nil and a message; an element is { name, attributes = { key = text }, text = all text directly inside, children = { element, … } }, names without their namespace prefix). No files, network, os, io, require, load, debug, print. Nothing is kept between events.
Card: title; labels: a list of text or { text, color }, color gray, blue, green, yellow or red; blocks, each with an optional title:
{ type = "text", text = … }, { type = "labels", labels = … }, { type = "keyvalue", items = { { key, value }, … } }, { type = "table", columns = { … }, rows = { { … }, … } }, { type = "code", code = …, language = "json" }.
History: a card with series = "shop" and numbers = { { "tests", 120 }, { "failed", 2 }, { "seconds", 12.4 } } adds one run to the history of that series, which stays when events are cleared. They go together; the order of numbers is kept. Give every run of a series the same names, with 0 where there is nothing. Names with a meaning: failed, or without it errors (the run is red unless 0; with neither it is red by a red label), warnings, skipped, tests, seconds (a time), percent; any other is a plain number. The series of two plugins are separate; "shop: PHPStan" goes into the group shop.
Caps: 500 ms, 128 MB of memory, title 300 characters, 20 labels of 100 characters, 50 blocks, 500 rows or items a block, 20 columns, 512 KB of text, a series of 100 characters, 10 numbers with names of 40; the newest 500 runs of a series are kept.
Only JSON objects and lists of at most 1 MB (4 MB for a plugin with takes.format = "any"), and for a plugin with takes.format "xml" or "any" XML of at most 4 MB, that no built-in module took reach a plugin. Plugins are asked in name order, the first that takes a request makes the card.
To answer the sender of a request add to the card reply = { status = 201, headers = { ["X-Id"] = "7" }, body = json.encode({ ok = true }) } (all optional; status 200, Content-Type application/json; body is text).

A plugin with a TCP port of its own has listen. The server opens the port, cuts the stream into messages and sends the reply:

return {
  api = 1,
  listen = { port = 5140, message = "line" },
  parse = function(msg)
    return { title = msg.bytes, reply = "OK\n" }  -- or nil: no card, no reply
  end,
}

message: "line"; "close" (all until the client closes its sending side); { length = 4, skip = 0, add = 0, little = false } (a length field of 1, 2, 4 or 8 bytes after skip bytes; add is added to its value: -4 when a 4-byte length counts itself); or function(bytes), which returns how many bytes the first message has, or nil when that is not known yet.
A protocol whose first message looks different needs the function. PostgreSQL clients start without the type byte that later messages have:
message = function(b) if #b < 5 then return nil end if b:byte(1) == 0 then return (string.unpack(">I4", b)) end return 1 + string.unpack(">I4", b, 2) end
msg: bytes (any bytes, without the line end for "line", else the whole message), port, remote, project, number (1 for the first message of the connection), state. Read and write binary data with string.unpack, string.pack, string.byte.
listen instead of match; with takes beside it the plugin reads HTTP requests too, and parse gets one or the other: input.bytes is there only for a message of the port.
parse returns the card and, if needed: reply (text of any bytes), state (kept for the next message of this connection as msg.state: text, number, boolean or a table of them, 64 KB; false clears it), close = true (after the reply), card = false (no card, for a ping).
Caps: 1 MB a message or a reply, 64 connections. A message that fails is stored as a card with the error and its bytes. Try it before saving: plugin_try with text ("PING\r\n") or hex ("00 04 70 69 6e 67") cuts these bytes into messages as the port would, at most 20 of them, and shows card, reply and error of each; state goes from one to the next. After saving, plugins_list shows whether the port is open (listen.open, else error). In Docker the port must also be published at docker run (-p 5140:5140); tell the person.

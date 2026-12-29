A plugin is one Lua file that returns a table:

return {
  api = 1,                                      -- required
  takes = {                                     -- checked before Lua runs; every key given must hold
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
req: method, path, query, headers (small-letter names), project, body (the decoded JSON; null is nil, a whole number over 64 bits is text).
Helpers: string, table, math, utf8, json.encode(value) (indented, keys sorted), json.decode(text) (the value, or nil and a message). No files, network, os, io, require, load, debug, print. Nothing is kept between events.
Card: title; labels: a list of text or { text, color }, color gray, blue, green, yellow or red; blocks, each with an optional title:
{ type = "text", text = … }, { type = "labels", labels = … }, { type = "keyvalue", items = { { key, value }, … } }, { type = "table", columns = { … }, rows = { { … }, … } }, { type = "code", code = …, language = "json" }.
Caps: 500 ms, 128 MB of memory, title 300 characters, 20 labels of 100 characters, 50 blocks, 500 rows or items a block, 20 columns, 512 KB of text.
Only JSON objects and lists of at most 1 MB that no built-in module took reach a plugin. Plugins are asked in name order, the first that takes a request makes the card.

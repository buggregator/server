-- Stripe webhooks: https://docs.stripe.com/api/events
local function money(amount, currency)
  if not amount then return nil end
  return string.format("%.2f %s", amount / 100, string.upper(currency or ""))
end

return {
  name = "stripe",

  match = function(req)
    local b = req.body
    return b.object == "event" and type(b.type) == "string" and type(b.data) == "table"
  end,

  parse = function(req)
    local event = req.body
    local o = event.data.object
    local labels = { { text = event.livemode and "live" or "test", color = event.livemode and "red" or "blue" } }
    if o.status then
      local color = ({ succeeded = "green", failed = "red" })[o.status] or "yellow"
      labels[#labels + 1] = { text = o.status, color = color }
    end

    local items = {
      { "Object", o.object },
      { "Id", o.id },
      { "Amount", money(o.amount, o.currency) },
      { "Refunded", money(o.amount_refunded, o.currency) },
      { "Customer", o.customer },
      { "Description", o.description },
      { "Error", o.failure_message },
      { "API version", event.api_version },
    }
    local shown = {}
    for _, item in ipairs(items) do
      if item[2] ~= nil then shown[#shown + 1] = item end
    end

    local blocks = { { type = "keyvalue", title = "Object", items = shown } }
    local card = o.payment_method_details and o.payment_method_details.card
    if card then
      blocks[#blocks + 1] = { type = "keyvalue", title = "Card", items = {
        { "Brand", card.brand },
        { "Number", "•••• " .. tostring(card.last4) },
        { "Expires", string.format("%02d/%d", card.exp_month, card.exp_year) },
        { "Country", card.country },
      } }
    end
    blocks[#blocks + 1] = { type = "code", title = "Full object", language = "json", code = json.encode(o) }

    return { title = event.type, labels = labels, blocks = blocks }
  end,
}

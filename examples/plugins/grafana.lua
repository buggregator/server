-- Grafana alerting, contact point «webhook»:
-- https://grafana.com/docs/grafana/latest/alerting/configure-notifications/manage-contact-points/integrations/webhook-notifier/
return {
  name = "grafana",

  match = function(req)
    local b = req.body
    return type(b.alerts) == "table" and b.receiver ~= nil and b.orgId ~= nil
  end,

  parse = function(req)
    local b = req.body
    local firing = b.status == "firing"
    local labels = { { text = b.status, color = firing and "red" or "green" } }
    for name, value in pairs(b.commonLabels or {}) do
      labels[#labels + 1] = name .. "=" .. value
    end

    local rows = {}
    for i, a in ipairs(b.alerts) do
      local values = {}
      for name, value in pairs(a.values or {}) do
        values[#values + 1] = string.format("%s = %.2f", name, value)
      end
      rows[i] = { a.status, a.labels.alertname, a.labels.zone, a.annotations.summary, table.concat(values, ", "), a.startsAt }
    end

    return {
      title = b.title,
      labels = labels,
      blocks = {
        { type = "table", title = "Alerts", columns = { "Status", "Alert", "Zone", "Summary", "Values", "Since" }, rows = rows },
        { type = "text", title = "Message", text = b.message },
      },
    }
  end,
}

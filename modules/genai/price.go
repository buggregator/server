package genai

import (
	_ "embed"
	"encoding/json"
	"log/slog"
	"path"
	"regexp"
	"strings"
)

// Prices are estimates of what the tokens of a call cost: the provider's
// public price of the standard tier. Discounts, server-side tools and media
// priced on their own are not in them.

//go:generate python3 update_prices.py

//go:embed prices.json
var embeddedPrices []byte

// Price is what a model's tokens cost, in USD per million tokens.
type Price struct {
	Input      float64  `json:"in"`
	Output     float64  `json:"out"`
	CacheRead  *float64 `json:"cr,omitempty"`    // default: Input
	CacheWrite *float64 `json:"cw,omitempty"`    // default: Input
	Write1h    *float64 `json:"cw_1h,omitempty"` // default: CacheWrite
	LongOver   int64    `json:"over,omitempty"`  // more input tokens than this…
	Long       *Price   `json:"long,omitempty"`  // …and the whole call has this price
	Provider   string   `json:"-"`               // of an override: only for this provider
	Model      string   `json:"-"`               // of an override: a name, * matches any text
}

type priceList struct {
	overrides []Price
	models    map[string]Price // "openai/gpt-4o"
}

func newPriceList(overrides []Price) *priceList {
	var file struct {
		Models map[string]Price `json:"models"`
	}
	if err := json.Unmarshal(embeddedPrices, &file); err != nil {
		slog.Error("genai: the price list cannot be read", "err", err)
	}
	return &priceList{overrides: overrides, models: file.Models}
}

// A dated release costs what its model does: gpt-4o-2024-08-06,
// claude-opus-4-5-20251101.
var modelDate = regexp.MustCompile(`[-@](\d{4}-\d{2}-\d{2}|\d{8})$`)

func (l *priceList) find(provider, model string) (Price, bool) {
	model = strings.ToLower(strings.TrimPrefix(model, "models/"))
	if model == "" {
		return Price{}, false
	}
	names := []string{model}
	if short := modelDate.ReplaceAllString(model, ""); short != model {
		names = append(names, short)
	}
	for _, n := range names {
		for _, o := range l.overrides {
			if o.Provider != "" && !strings.EqualFold(o.Provider, provider) {
				continue
			}
			if ok, _ := path.Match(strings.ToLower(strings.ReplaceAll(o.Model, "/", "\x00")), strings.ReplaceAll(n, "/", "\x00")); ok {
				return o, true
			}
		}
	}
	for _, n := range names {
		if p, ok := l.models[provider+"/"+n]; ok {
			return p, true
		}
	}
	return Price{}, false
}

// cost estimates a call; nil when the price or the token counts are unknown.
// A wrong number is worse than none: another service tier has other prices.
func (l *priceList) cost(c *Call) *float64 {
	if c.Input == nil || c.Output == nil || c.fast || c.partial {
		return nil
	}
	switch strings.ToLower(c.serviceTier) {
	case "", "auto", "default", "standard", "on_demand":
	default:
		return nil
	}
	p, ok := l.find(c.Provider, c.Model)
	if !ok {
		if p, ok = l.find(c.Provider, c.RequestModel); !ok {
			return nil
		}
	}
	if p.Long != nil && *c.Input > p.LongOver {
		p = *p.Long
	}
	or := func(v *float64, def float64) float64 {
		if v == nil {
			return def
		}
		return *v
	}
	cached, write := val(c.Cached), val(c.CacheWrite)
	write1h := min(c.cacheWrite1h, write)
	fresh := max(*c.Input-cached-write, 0)
	writePrice := or(p.CacheWrite, p.Input)
	usd := (float64(fresh)*p.Input +
		float64(cached)*or(p.CacheRead, p.Input) +
		float64(write-write1h)*writePrice +
		float64(write1h)*or(p.Write1h, writePrice) +
		float64(*c.Output)*p.Output) / 1e6
	return &usd
}

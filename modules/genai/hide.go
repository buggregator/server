package genai

import "github.com/buggregator/server/v2/internal/secrets"

// hide takes the keys a call was sent with out of its texts: a provider may
// repeat one in an error, a model in its answer. Before finalize, which cuts
// the texts.
func (c *Call) hide(keys *secrets.Keys) {
	c.Error = keys.Text(c.Error)
	d := &c.Detail
	for _, msgs := range [][]Message{d.Messages, d.Output} {
		for i := range msgs {
			for j := range msgs[i].Parts {
				p := &msgs[i].Parts[j]
				p.Content, p.Name, p.URI = keys.Text(p.Content), keys.Text(p.Name), keys.Text(p.URI)
				p.Arguments, p.Response = hideIn(p.Arguments, keys), hideIn(p.Response, keys)
			}
		}
	}
	for i := range d.Tools {
		t := &d.Tools[i]
		t.Name, t.Description, t.Parameters = keys.Text(t.Name), keys.Text(t.Description), hideIn(t.Parameters, keys)
	}
	for k, v := range d.Params {
		d.Params[k] = hideIn(v, keys)
	}
}

// hideIn is v, a decoded JSON value, without the keys in its texts.
func hideIn(v any, keys *secrets.Keys) any {
	switch t := v.(type) {
	case string:
		return keys.Text(t)
	case []any:
		out := make([]any, len(t))
		for i := range t {
			out[i] = hideIn(t[i], keys)
		}
		return out
	case object:
		out := make(object, len(t))
		for k, one := range t {
			out[keys.Text(k)] = hideIn(one, keys)
		}
		return out
	}
	return v
}

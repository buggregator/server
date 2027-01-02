package genai

import "github.com/buggregator/server/v2/internal/secrets"

// hide takes the keys a call was sent with out of its texts: a provider may
// repeat one in an error, a model in its answer. Before finalize, which cuts
// the texts.
func (c *Call) hide(keys *secrets.Keys) {
	clean := func(texts ...*string) {
		for _, s := range texts {
			*s = keys.Text(*s)
		}
	}
	clean(&c.Error, &c.Model, &c.RequestModel, &c.ResponseID, &c.ConversationID, &c.FinishReason)
	d := &c.Detail
	for _, msgs := range [][]Message{d.Messages, d.Output} {
		for i := range msgs {
			clean(&msgs[i].Role, &msgs[i].FinishReason)
			for j := range msgs[i].Parts {
				p := &msgs[i].Parts[j]
				clean(&p.Content, &p.ID, &p.Name, &p.URI, &p.FileID, &p.MimeType)
				p.Arguments, p.Response = hideIn(p.Arguments, keys), hideIn(p.Response, keys)
			}
		}
	}
	for i := range d.Tools {
		t := &d.Tools[i]
		clean(&t.Type, &t.Name, &t.Description)
		t.Parameters = hideIn(t.Parameters, keys)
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

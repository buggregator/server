package eventmatch

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/event"
)

// ListTime is how long a list checks events against conditions no index
// knows, before it answers with what it has.
const ListTime = 5 * time.Second

// Conditions are those of one request on the events.
type Conditions struct {
	views *event.PreviewRegistry
	where map[string][]*regexp.Regexp // any of the values of each field
	text  *Text
	types []string // the only ones that have all the fields of where
}

var whereParam = regexp.MustCompile(`^where\[([^\[\]]*)\](?:\[\])?$`)

func isWhere(name string) bool { return name == "where" || strings.HasPrefix(name, "where[") }

// Parse reads where[field]=value, search and match; nil without any.
func Parse(q url.Values, views *event.PreviewRegistry) (*Conditions, error) {
	c := &Conditions{views: views, where: map[string][]*regexp.Regexp{}}
	var known map[string][]string
	for _, name := range slices.Sorted(maps.Keys(q)) {
		if !isWhere(name) {
			continue
		}
		m := whereParam.FindStringSubmatch(name)
		if m == nil || m[1] == "" {
			return nil, fmt.Errorf("%s: name the field, as where[level]=error", name)
		}
		if known == nil {
			known = views.Fields()
		}
		types, ok := known[m[1]]
		if !ok {
			return nil, fmt.Errorf("%s: no event has the field %q; the fields: %s", name, m[1],
				strings.Join(slices.Sorted(maps.Keys(known)), ", "))
		}
		if len(c.where) == 0 {
			c.types = slices.Clone(types)
		} else {
			c.types = slices.DeleteFunc(c.types, func(t string) bool { return !slices.Contains(types, t) })
		}
		for _, v := range q[name] {
			if strings.TrimSpace(v) == "" {
				return nil, fmt.Errorf("%s: empty, leave it out instead", name)
			}
			re, err := wildcard(v)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			c.where[m[1]] = append(c.where[m[1]], re)
		}
	}
	var err error
	if c.text, err = ParseText(q); err != nil {
		return nil, err
	}
	if len(c.where) == 0 && c.text == nil {
		return nil, nil
	}
	return c, nil
}

// Without is q without the parameters Parse reads.
func Without(q url.Values) url.Values {
	rest := url.Values{}
	for name, values := range q {
		if !isWhere(name) && name != "search" && name != "match" {
			rest[name] = values
		}
	}
	return rest
}

// wildcard matches a whole value in any case, with * for any characters.
func wildcard(value string) (*regexp.Regexp, error) {
	parts := strings.Split(value, "*")
	for i := range parts {
		parts[i] = regexp.QuoteMeta(parts[i])
	}
	re, err := regexp.Compile(`(?is)\A` + strings.Join(parts, ".*") + `\z`)
	if err != nil {
		return nil, errors.New("not a value to look for")
	}
	return re, nil
}

// Narrow lets the store leave out the types that cannot match.
func (c *Conditions) Narrow(opts *event.FindOptions) {
	if len(c.where) == 0 || opts.Type != "" {
		return
	}
	types := slices.Clone(c.types)
	if len(opts.Types) > 0 {
		types = slices.DeleteFunc(types, func(t string) bool { return !slices.Contains(opts.Types, t) })
	}
	if len(types) == 0 {
		types = []string{""} // no type has all the fields: nothing matches
	}
	opts.Types = types
}

// Match reports whether an event meets the conditions; it implements
// event.MatchFunc. The error is a *LimitError.
func (c *Conditions) Match(ev event.Event) (bool, error) {
	summary, fields := c.views.Describe(ev)
	for name, any := range c.where {
		if !matchesAny(any, fields[name]) {
			return false, nil
		}
	}
	if c.text == nil {
		return true, nil
	}
	return c.text.Matches(func() string { return summary }, func() string { return c.views.Text(ev) })
}

func matchesAny(patterns []*regexp.Regexp, value any) bool {
	values, ok := value.([]string)
	if !ok {
		if value == nil {
			return false
		}
		values = []string{event.ScalarString(value)}
	}
	for _, v := range values {
		for _, re := range patterns {
			if re.MatchString(v) {
				return true
			}
		}
	}
	return false
}

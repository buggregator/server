package mcpcli

import "strings"

// agent is a program whose MCP servers attach puts Buggregator before. What is
// the same for all of them is in attach.go: which server, by which name and
// address, and why one is left alone.
type agent interface {
	word() string  // on the command line and in our file
	title() string // for the person
	// there reports whether the person uses it: it has settings.
	there() bool
	// settings reads the servers it has in this folder.
	settings() (*settings, error)
	// refuses says why the agent's own rules let an entry be as it is, "" for none.
	refuses(s *settings, name string, e entry, from string) (why string)
	// fits says why the planned entry cannot be written.
	fits(s *settings, ch *change) (why string)
	// ours reports whether an entry is as a record says we wrote it.
	ours(r *record, now entry) bool
	// tell says what else a yes means, or why there will be no change.
	tell(s *settings, changes []*change) error
	// mayWrite makes sure that the settings can be written.
	mayWrite() error
	// put writes the new entry in place of the old one and keeps its record.
	// why tells that it did not, for a reason of this entry.
	put(s *settings, st *state, ch *change) (why string, err error)
	// beforeBack is mayWrite for takeBack.
	beforeBack(s *settings, mine []*record) error
	// takeBack puts the old entry back and drops the record. why tells that the
	// entry is to stay.
	takeBack(st *state, r *record) (why string, err error)
}

func (c *cli) agents() []agent {
	return []agent{&claude{c}, newCodex(c), newCursor(c), newVSCode(c), newCopilot(c)}
}

// agent finds one by its word, nil for none.
func (c *cli) agent(word string) agent {
	for _, a := range c.agents() {
		if a.word() == word {
			return a
		}
	}
	return nil
}

// found tells which agents are on this machine, when attach has no name.
func (c *cli) found() error {
	first := ""
	var known []string
	for _, a := range c.agents() {
		known = append(known, a.word()+" ("+a.title()+")")
		if !a.there() {
			continue
		}
		if first == "" {
			first = a.word()
			c.say("Programs with MCP servers found here:")
		}
		s, err := a.settings()
		if err != nil {
			c.say("  %-8s %s: %v", a.word(), a.title(), err)
			continue
		}
		c.say("  %-8s %s, MCP servers: %d", a.word(), a.title(), len(s.names()))
	}
	if first == "" {
		c.say("No program with settings that Buggregator can change is found here. It knows: %s.", strings.Join(known, ", "))
		return errSaid
	}
	c.say("Nothing is changed. Name one: buggregator mcp attach %s", first)
	return errSaid
}

// where is the place of the settings, for the person.
func (s *settings) where() string { return firstOf(s.dir, s.path) }

// inDir is s for an agent with settings for one folder, "" for others.
func (s *settings) inDir(text string) string {
	if s.dir == "" {
		return ""
	}
	return text
}

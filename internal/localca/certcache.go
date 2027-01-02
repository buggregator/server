package localca

import (
	"container/list"
	"crypto/tls"
	"strings"
	"sync"
	"time"
)

const (
	// maxHostCerts bounds the certificates kept for hosts: a long run that
	// meets many hosts (a crawler, random subdomains) must not grow forever.
	maxHostCerts = 1024
	// hostCertRenewBefore: a host certificate this close to its end is made anew.
	hostCertRenewBefore = 24 * time.Hour
)

// certCache keeps the certificates of the hosts used last. The zero value is ready.
type certCache struct {
	mu     sync.Mutex
	byHost map[hostKey]*list.Element
	recent list.List // of hostCert, the one used last in front
}

// hostKey is what a certificate is for. host may be any text a client sent: it
// must not pass for a host with other names.
type hostKey struct{ host, also string }

type hostCert struct {
	key  hostKey
	cert *tls.Certificate
}

// get returns the certificate for key, nil when there is none or it ends soon.
func (c *certCache) get(key hostKey) *tls.Certificate {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.byHost[key]
	if !ok {
		return nil
	}
	cert := el.Value.(hostCert).cert
	if time.Until(cert.Leaf.NotAfter) < hostCertRenewBefore {
		c.remove(el)
		return nil
	}
	c.recent.MoveToFront(el)
	return cert
}

// put keeps cert for key and drops the host not used for the longest time
// when there are too many.
func (c *certCache) put(key hostKey, cert *tls.Certificate) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.byHost[key]; ok {
		c.remove(el)
	}
	if c.byHost == nil {
		c.byHost = make(map[hostKey]*list.Element)
	}
	c.byHost[key] = c.recent.PushFront(hostCert{key, cert})
	if c.recent.Len() > maxHostCerts {
		c.remove(c.recent.Back())
	}
}

func (c *certCache) remove(el *list.Element) {
	delete(c.byHost, el.Value.(hostCert).key)
	c.recent.Remove(el)
}

// Hosts makes the certificates of hosts and keeps those used last.
type Hosts struct {
	ca    *Store
	cache certCache
}

func NewHosts(ca *Store) *Hosts { return &Hosts{ca: ca} }

// Cert returns the certificate of host, which also has the other names.
func (h *Hosts) Cert(host string, also ...string) (*tls.Certificate, error) {
	key := hostKey{host, strings.Join(also, " ")}
	if cert := h.cache.get(key); cert != nil {
		return cert, nil
	}
	ca, err := h.ca.Get()
	if err != nil {
		return nil, err
	}
	cert, err := generateHostCert(ca, host, also...)
	if err != nil {
		return nil, err
	}
	h.cache.put(key, cert)
	return cert, nil
}

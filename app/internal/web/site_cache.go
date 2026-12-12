package web

import (
	"container/list"
	"sync"

	"copperforge/internal/preview"
)

// A succeeded step's output never changes (retries only reset unfinished
// steps, and run IDs are never reused), so its design site is parsed once
// and kept in a small LRU (issue #85). The design site handler serves every
// file of a page load from it, and the run panel, refreshed on every status
// event, no longer re-parses each succeeded step.
const (
	siteCacheEntries = 32
	siteCacheBytes   = 16 << 20 // total file content kept
)

type siteKey struct{ run, step int64 }

type siteEntry struct {
	key   siteKey
	site  preview.Site
	paths []string // site.Paths(), computed once
	ok    bool     // the output holds a site
	size  int
}

// siteCache is a bounded LRU of extracted design sites. The zero value is
// ready to use.
type siteCache struct {
	mu    sync.Mutex
	ll    list.List // front = most recently used
	items map[siteKey]*list.Element
	size  int
}

func (c *siteCache) get(k siteKey) (siteEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[k]
	if !ok {
		return siteEntry{}, false
	}
	c.ll.MoveToFront(el)
	return el.Value.(siteEntry), true
}

func (c *siteCache) put(e siteEntry) {
	if e.size > siteCacheBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.items == nil {
		c.items = map[siteKey]*list.Element{}
	}
	if el, ok := c.items[e.key]; ok {
		c.size -= el.Value.(siteEntry).size
		c.ll.Remove(el)
	}
	c.items[e.key] = c.ll.PushFront(e)
	c.size += e.size
	for c.ll.Len() > siteCacheEntries || c.size > siteCacheBytes {
		last := c.ll.Back()
		old := last.Value.(siteEntry)
		c.ll.Remove(last)
		delete(c.items, old.key)
		c.size -= old.size
	}
}

// stepSite returns the design site in the output of a succeeded step,
// parsing it only on a cache miss. Callers must pass succeeded steps only.
func (s *Server) stepSite(runID, stepID int64, output string) siteEntry {
	k := siteKey{runID, stepID}
	if e, ok := s.sites.get(k); ok {
		return e
	}
	e := siteEntry{key: k}
	if site, ok := preview.ExtractSite(output); ok {
		e.site, e.paths, e.ok = site, site.Paths(), true
		for p, body := range site {
			e.size += len(p) + len(body)
		}
	}
	s.sites.put(e)
	return e
}

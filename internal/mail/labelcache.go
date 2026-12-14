package mail

import (
	"slices"
	"sync"

	"github.com/ProtonMail/go-proton-api"
)

// labelCache keeps labels and message counts for one unseal, fetched on the
// first read and then changed by the core event stream. A nil cache (no
// event loop running) holds nothing. gen changes with every event, so a
// fetch that started before one is returned but not kept.
type labelCache struct {
	mu     sync.Mutex
	gen    int
	labels []proton.Label
	counts map[string]proton.MessageGroupCount
}

func (c *labelCache) get() ([]proton.Label, map[string]proton.MessageGroupCount, int) {
	if c == nil {
		return nil, nil, 0
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	return slices.Clone(c.labels), c.counts, c.gen
}

func (c *labelCache) keep(gen int, labels []proton.Label, counts map[string]proton.MessageGroupCount) {
	if c == nil {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.gen == gen {
		c.labels, c.counts = labels, counts
	}
}

func (c *labelCache) reset() {
	if c == nil {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	c.gen++
	c.labels, c.counts = nil, nil
}

func (c *labelCache) applyLabel(ev proton.LabelEvent) {
	if c == nil {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	c.gen++

	if c.labels == nil {
		return
	}

	i := slices.IndexFunc(c.labels, func(l proton.Label) bool { return l.ID == ev.ID })

	switch {
	case ev.Action == proton.EventDelete:
		if i >= 0 {
			c.labels = slices.Delete(c.labels, i, i+1)
		}
	case i >= 0:
		c.labels[i] = ev.Label
	default:
		c.labels = append(c.labels, ev.Label)
	}
}

// applyCounts merges counts by label: an event may list only the labels
// whose counts changed.
func (c *labelCache) applyCounts(counts []proton.MessageGroupCount) {
	if c == nil {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	c.gen++

	if c.counts == nil {
		return
	}

	next := make(map[string]proton.MessageGroupCount, len(c.counts))
	for k, v := range c.counts {
		next[k] = v
	}

	for _, n := range counts {
		next[n.LabelID] = n
	}

	c.counts = next
}

func (c *labelCache) dropCounts() {
	if c == nil {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	c.gen++
	c.counts = nil
}

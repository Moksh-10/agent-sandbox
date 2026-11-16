package dispatch

import (
	"sync"

	"github.com/Moksh-10/agent-sandbox/sandbox"
)

// PortBook is the host-side map of who is listening where. Filled only from
// worker signals (observed listens), never from a claim the model makes.
type PortBook struct {
	mu   sync.RWMutex
	byID map[string][]sandbox.PortListen
}

func NewPortBook() *PortBook {
	return &PortBook{byID: make(map[string][]sandbox.PortListen)}
}

func (b *PortBook) Record(listens ...sandbox.PortListen) {
	if b == nil || len(listens) == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, l := range listens {
		id := l.SandboxID
		cur := b.byID[id]
		replaced := false
		for i := range cur {
			if cur[i].Port == l.Port && cur[i].Addr == l.Addr {
				cur[i] = l
				replaced = true
				break
			}
		}
		if !replaced {
			cur = append(cur, l)
		}
		b.byID[id] = cur
	}
}

func (b *PortBook) List(id string) []sandbox.PortListen {
	if b == nil {
		return nil
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make([]sandbox.PortListen, len(b.byID[id]))
	copy(out, b.byID[id])
	return out
}

// ForkBook tracks parent→child sandbox relationships after a CoW fork.
type ForkBook struct {
	mu       sync.RWMutex
	children map[string]string // child → parent
	meta     map[string]forkMeta
}

type forkMeta struct {
	ParentID  string
	Workspace string
	Mailbox   sandbox.ForkMailbox
}

func NewForkBook() *ForkBook {
	return &ForkBook{
		children: make(map[string]string),
		meta:     make(map[string]forkMeta),
	}
}

func (f *ForkBook) Record(parentID, childID, workspace string, mbox sandbox.ForkMailbox) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.children[childID] = parentID
	f.meta[childID] = forkMeta{ParentID: parentID, Workspace: workspace, Mailbox: mbox}
}

func (f *ForkBook) ParentOf(childID string) (string, bool) {
	if f == nil {
		return "", false
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	p, ok := f.children[childID]
	return p, ok
}

func (f *ForkBook) Meta(childID string) (forkMeta, bool) {
	if f == nil {
		return forkMeta{}, false
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	m, ok := f.meta[childID]
	return m, ok
}

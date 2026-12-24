package core

import (
	"strings"
	"time"

	panel "github.com/wyx2685/v2node/api/v2board"
	"github.com/wyx2685/v2node/common/format"
	"github.com/wyx2685/v2node/core/app/dispatcher"
)

// carryIdle is how long a replaced core is still read after its last
// connection of a node ended and its last byte was counted.
const carryIdle = 10 * time.Minute

// Carry is what is left of a node on a core that has been replaced: traffic
// not reported yet, and the connections that stay open across a reload.
//
// Replacing the core closes its listeners, not its connections: those run on
// and keep counting on the old core. Attached to the node's new core, their
// traffic is reported with the node's own, and removing a user ends them too.
type Carry struct {
	users      *UserMap
	dispatcher *dispatcher.DefaultDispatcher
	tag        string
	lastUsed   time.Time
}

// Detach returns what the node leaves behind on this core, for Attach on the
// core that replaces it. Call it once the node's controller is closed.
func (vc *V2Core) Detach(tag string) []*Carry {
	vc.carryLock.Lock()
	defer vc.carryLock.Unlock()
	left := vc.carries[tag]
	delete(vc.carries, tag)
	if vc.dispatcher == nil {
		return left
	}
	return append(left, &Carry{users: vc.users, dispatcher: vc.dispatcher, tag: tag, lastUsed: time.Now()})
}

// Attach adds what the node left on earlier cores to its counters here. The
// tag may differ from the old one (it holds the protocol).
func (vc *V2Core) Attach(tag string, left []*Carry) {
	if len(left) == 0 {
		return
	}
	vc.carryLock.Lock()
	defer vc.carryLock.Unlock()
	if vc.carries == nil {
		vc.carries = make(map[string][]*Carry)
	}
	vc.carries[tag] = append(vc.carries[tag], left...)
}

// CloseLinks ends every open connection of the node, for a node that is gone
// for good: nobody would count them any more.
func (vc *V2Core) CloseLinks(tag string) {
	vc.carryLock.Lock()
	defer vc.carryLock.Unlock()
	for _, c := range append([]*Carry{{users: vc.users, dispatcher: vc.dispatcher, tag: tag}}, vc.carries[tag]...) {
		if c.dispatcher == nil {
			continue
		}
		for _, email := range c.emails() {
			c.dispatcher.UnregisterUser(email)
		}
	}
}

// carriedTraffic drains what the replaced cores counted for the node, and
// lets go of those that have nothing left to count.
func (vc *V2Core) carriedTraffic(tag string, sum *trafficSum) {
	vc.carryLock.Lock()
	defer vc.carryLock.Unlock()
	kept := vc.carries[tag][:0]
	for _, c := range vc.carries[tag] {
		// Look for open connections before draining: what one of them counts
		// in between is drained below or the next time.
		open := c.hasLinks()
		if n := c.users.drain(c.dispatcher, c.tag, 0, sum); n > 0 || open {
			c.lastUsed = time.Now()
		}
		if time.Since(c.lastUsed) < carryIdle {
			kept = append(kept, c)
		}
	}
	if len(kept) == 0 {
		delete(vc.carries, tag)
		return
	}
	vc.carries[tag] = kept
}

// dropCarried ends the connections removed users still have on replaced cores.
func (vc *V2Core) dropCarried(tag string, users []panel.UserInfo) {
	vc.carryLock.Lock()
	defer vc.carryLock.Unlock()
	for _, c := range vc.carries[tag] {
		for i := range users {
			c.dispatcher.UnregisterUser(format.UserTag(c.tag, users[i].Uuid))
		}
	}
}

func (c *Carry) emails() []string {
	c.users.mapLock.RLock()
	defer c.users.mapLock.RUnlock()
	prefix := format.UserTag(c.tag, "")
	var out []string
	for email := range c.users.uidMap {
		if strings.HasPrefix(email, prefix) {
			out = append(out, email)
		}
	}
	return out
}

func (c *Carry) hasLinks() bool {
	for _, email := range c.emails() {
		if c.dispatcher.HasLinks(email) {
			return true
		}
	}
	return false
}

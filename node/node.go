package node

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"

	log "github.com/sirupsen/logrus"
	panel "github.com/wyx2685/v2node/api/v2board"
	"github.com/wyx2685/v2node/common/spool"
	"github.com/wyx2685/v2node/conf"
	"github.com/wyx2685/v2node/core"
	"github.com/wyx2685/v2node/limiter"
)

// Nodes runs every node of the config file on one Xray core.
//
// The nodes share the core, so changing one node replaces the core for all of
// them. That is why nothing running is touched before the new configs have
// passed a check (core.Check): a value the core cannot take leaves its node on
// the last config that worked, and the other nodes alone. What only shows
// when the new core starts sends that node back to its last working config.
//
// All methods are for one goroutine; the controllers' tasks only use the
// channels and each node's state.
type Nodes struct {
	conf    *conf.Conf
	core    *core.V2Core
	slots   []*slot
	changed chan struct{}
	stuck   chan struct{}
}

// slot is one node of the config file.
type slot struct {
	conf  conf.NodeConfig
	state *state
	ctl   *Controller   // nil while the node does not run
	try   *launch       // of a node that does not run: what was fetched so far
	carry []*core.Carry // counters and connections left on earlier cores
}

// plan is what one slot should run on the next core.
type plan struct {
	slot *slot
	launch
	from *Controller // the config is this running controller's
	last *plan       // to go back to if this does not start; nil: nothing
}

// New returns no nodes yet; Load starts them.
func New() *Nodes {
	return &Nodes{changed: make(chan struct{}, 1), stuck: make(chan struct{}, 1)}
}

// Changed fires when the panel has a new config for a node: call Refresh.
func (n *Nodes) Changed() <-chan struct{} { return n.changed }

// Stuck fires when a node's task hangs: call Load with the same config.
func (n *Nodes) Stuck() <-chan struct{} { return n.stuck }

// Waiting reports whether a node does not run what it should, so that Refresh
// is worth calling now and then.
func (n *Nodes) Waiting() bool {
	for _, s := range n.slots {
		if s.ctl == nil || s.state.open() {
			return true
		}
	}
	return false
}

// Load runs the nodes of c, with everything read from the panel again.
//
// On the first start, nodes that cannot run are left out as long as one can;
// Refresh tries them again. Later, no answer for a node (a wrong id or key in
// c, a panel that is down) fails the whole Load, and everything keeps running
// as it was. After an error, Running tells whether that is so.
func (n *Nodes) Load(c *conf.Conf) error {
	first := n.core == nil
	old := make(map[string]*slot, len(n.slots))
	for _, s := range n.slots {
		old[nodeKey(&s.conf)] = s
	}
	slots := make([]*slot, 0, len(c.NodeConfigs))
	var plans []*plan
	var errs []error
	for i := range c.NodeConfigs {
		nc := c.NodeConfigs[i]
		key := nodeKey(&nc)
		s := old[key]
		delete(old, key)
		known := s != nil
		if !known {
			s = &slot{conf: nc, state: newState(key)}
		}
		s.try = nil
		s.state.hurry()
		p, err := n.fresh(s, nc)
		var refused *refusedError
		switch {
		case err == nil:
			plans = append(plans, p)
		case errors.As(err, &refused) && s.ctl != nil:
			// Its form in the panel is wrong, the config file is not.
			keep := n.keep(s)
			keep.conf = nc
			plans = append(plans, keep)
		case errors.As(err, &refused), first, known && s.ctl == nil:
			s.leftOut(err)
			errs = append(errs, fmt.Errorf("%s: %w", key, err))
		default:
			return fmt.Errorf("%s: %w", key, err)
		}
		slots = append(slots, s)
	}
	if len(plans) == 0 {
		return fmt.Errorf("no node can run: %w", errors.Join(errs...))
	}
	gone := make([]*slot, 0, len(old))
	for _, s := range old {
		gone = append(gone, s)
	}
	if err := n.replace(c, plans, gone); err != nil {
		return err
	}
	n.slots = slots
	for i := range n.slots {
		n.slots[i].conf = c.NodeConfigs[i]
	}
	warnOrphanSpools(c.NodeConfigs)
	return nil
}

// Refresh takes over new configs from the panel and tries again what could not
// run before. It reports whether anything changed; if not, nothing was
// touched.
func (n *Nodes) Refresh() (changed bool, err error) {
	var plans []*plan
	for _, s := range n.slots {
		p := n.next(s)
		if p != nil {
			changed = true
		} else if s.ctl != nil {
			p = n.keep(s)
		} else {
			continue
		}
		plans = append(plans, p)
	}
	if !changed {
		return false, nil
	}
	return true, n.replace(n.conf, plans, nil)
}

// next returns what the slot should run instead of what it runs, or nil.
func (n *Nodes) next(s *slot) *plan {
	if s.ctl == nil {
		p, err := n.fresh(s, s.conf)
		if err != nil {
			s.leftOut(err)
		}
		return p
	}
	info := s.state.pending()
	if info == nil {
		return nil
	}
	if info.Hash == s.ctl.info.Hash {
		s.state.back()
		return nil
	}
	p := n.keep(s)
	p.info, p.last = info, n.keep(s)
	if n.check(p) != nil {
		return nil
	}
	return p
}

// keep returns the slot's plan to go on with what it runs. The panel client
// is a new one: a task of the old controller may still be using the old, and
// the first answers to the new one bring the node up to date.
func (n *Nodes) keep(s *slot) *plan {
	p := &plan{slot: s, from: s.ctl}
	p.conf, p.info = *s.ctl.conf, s.ctl.info
	return p
}

// refusedError is why a config from the panel cannot run.
type refusedError struct{ reason string }

func (e *refusedError) Error() string { return e.reason }

// fresh reads the slot's config and users from the panel and checks them. The
// result has passed the check; if there is none, the state knows why.
func (n *Nodes) fresh(s *slot, nc conf.NodeConfig) (*plan, error) {
	ctx := context.Background()
	if s.try == nil {
		api, err := panel.New(&nc)
		if err != nil {
			return nil, err
		}
		s.try = &launch{conf: nc, api: api}
	}
	t := s.try
	running := s.ctl != nil
	info, err := t.api.GetNodeInfo(ctx)
	var bad *panel.ConfigError
	switch {
	case errors.As(err, &bad):
		s.state.refuse(refusal{hash: bad.Hash, reason: bad.Error(), unread: true}, running)
		return nil, &refusedError{bad.Error()}
	case err != nil:
		return nil, fmt.Errorf("get node info error: %w", err)
	case info != nil:
		t.info = info
	case t.info == nil:
		return nil, errors.New("the panel gave no node config")
	}
	if !running && s.state.waiting(t.info.Hash) {
		return nil, &refusedError{"refused before"}
	}
	users, err := t.api.GetUserList(ctx)
	if err != nil {
		return nil, fmt.Errorf("get user list error: %w", err)
	}
	if users != nil {
		t.users = users
	}
	if t.users == nil {
		t.users = []panel.UserInfo{}
	}
	if t.alive, err = t.api.GetUserAlive(ctx); err != nil {
		return nil, fmt.Errorf("failed to get user alive list: %w", err)
	}
	p := &plan{slot: s, launch: *t}
	if running {
		p.last = n.keep(s)
	}
	if err := n.check(p); err != nil {
		return nil, err
	}
	return p, nil
}

// leftOut notes why the slot does not run. A refused config is in its state
// already.
func (s *slot) leftOut(err error) {
	var refused *refusedError
	if !errors.As(err, &refused) {
		s.state.unreachable(err)
	}
}

// check finds out whether the plan can run, next to the running core. A
// config that cannot is refused in the slot's state.
func (n *Nodes) check(p *plan) error {
	v := n.core
	if v == nil {
		v = core.New(conf.New())
		if err := v.Start(nil); err != nil {
			return err
		}
		defer v.Close()
	}
	users := p.users
	if p.from != nil {
		users, _ = p.from.lists()
	}
	ctl := newController(&p.launch, p.slot.state)
	err := func() error {
		if p.info.Security == panel.Tls {
			if err := ctl.requestCert(); err != nil {
				return fmt.Errorf("request cert error: %w", err)
			}
		}
		return v.Check(p.info, users, !n.holds(p.info.Common.ServerPort))
	}()
	if err == nil {
		return nil
	}
	if run := p.slot.ctl; run != nil && run.info.Security == panel.Tls && run.info.Common.CertInfo.CertMode == "remote" {
		// The refused config's certificate may be in the running one's files.
		if err := run.requestCert(); err != nil {
			log.WithField("tag", run.tag).WithError(err).Warn("Could not restore the certificate")
		}
	}
	reason := p.info.Scrub(err.Error())
	p.slot.state.refuse(refusal{hash: p.info.Hash, reason: reason}, p.slot.ctl != nil)
	return &refusedError{reason}
}

// holds reports whether a running node listens on the port.
func (n *Nodes) holds(port int) bool {
	for _, s := range n.slots {
		if s.ctl != nil && s.ctl.info.Common.ServerPort == port {
			return true
		}
	}
	return false
}

// replace stops the running core and starts the plans on a new one. A node
// that does not start after all goes back to its last working config, or is
// left out if it has none; an error means nothing runs any more.
func (n *Nodes) replace(c *conf.Conf, plans []*plan, gone []*slot) error {
	for _, s := range gone {
		if s.ctl != nil {
			// Nobody will count this node's connections any more.
			n.core.CloseLinks(s.ctl.tag)
		}
	}
	n.stop(append(plannedSlots(plans), gone...))
	before := n.conf
	for {
		failed, err := n.start(c, plans)
		if err == nil {
			n.conf = c
			runtime.GC()
			return nil
		}
		n.stop(plannedSlots(plans))
		if failed == nil {
			// The core itself: go back with every node, then with the
			// config file's settings.
			back := false
			for i, p := range plans {
				if p.last != nil {
					plans[i], back = p.last, true
				}
			}
			if !back && (before == nil || before == c) {
				return fmt.Errorf("start core error: %w", err)
			}
			if !back {
				c, before = before, nil
			}
			log.WithError(err).Error("The new core does not start, going back to the last working configs")
			continue
		}
		p := plans[failed.index]
		r := refusal{hash: p.info.Hash, reason: p.info.Scrub(err.Error()), wait: lateRetry}
		if p.last == nil && p.from != nil {
			r.wait = firstRetry // it did run: the next try checks it first
		}
		p.slot.state.refuse(r, p.last != nil)
		if p.last != nil {
			plans[failed.index] = p.last
			continue
		}
		plans = append(plans[:failed.index], plans[failed.index+1:]...)
		if len(plans) == 0 {
			return fmt.Errorf("no node can run: %w", err)
		}
	}
}

func plannedSlots(plans []*plan) []*slot {
	out := make([]*slot, len(plans))
	for i, p := range plans {
		out[i] = p.slot
	}
	return out
}

// failedPlan names the plan that did not start.
type failedPlan struct{ index int }

// start runs the plans on a new core.
func (n *Nodes) start(c *conf.Conf, plans []*plan) (*failedPlan, error) {
	infos := make([]*panel.NodeInfo, len(plans))
	for i, p := range plans {
		infos[i] = p.info
	}
	n.core = core.New(c)
	if err := n.core.Start(infos); err != nil {
		return nil, err
	}
	for i, p := range plans {
		if p.from != nil {
			p.users, p.alive = p.from.lists()
		}
		l := p.launch
		if l.api == nil {
			api, err := panel.New(&l.conf)
			if err != nil {
				return &failedPlan{i}, err
			}
			l.api = api
		}
		ctl := newController(&l, p.slot.state)
		ctl.changed, ctl.stuck = n.changed, n.stuck
		if err := ctl.Start(n.core); err != nil {
			limiter.DeleteLimiter(ctl.tag)
			return &failedPlan{i}, fmt.Errorf("start node controller [%s-%d] error: %w", l.conf.APIHost, l.conf.NodeID, err)
		}
		n.core.Attach(ctl.tag, p.slot.carry)
		p.slot.carry = nil
		p.slot.ctl = ctl
		if p.from == nil || p.info != p.from.info {
			p.slot.state.started(p.info)
		}
		p.slot.try = nil
	}
	return nil, nil
}

// stop closes the slots' controllers and the core. Each controller reports
// its traffic first; what could not be reported, and connections that are
// still open, stay with the slot for the next core.
func (n *Nodes) stop(slots []*slot) {
	if n.core == nil {
		return
	}
	for _, s := range slots {
		if s.ctl == nil {
			continue
		}
		if err := s.ctl.Close(); err != nil {
			log.WithField("tag", s.ctl.tag).WithError(err).Warn("Close node failed")
		}
		s.carry = append(s.carry, n.core.Detach(s.ctl.tag)...)
		s.ctl = nil
	}
	if err := n.core.Close(); err != nil {
		log.WithError(err).Warn("Close core failed")
	}
	n.core = nil
}

// Running reports whether any node runs.
func (n *Nodes) Running() bool { return n.core != nil }

// Close stops everything; every node reports its traffic first.
func (n *Nodes) Close() { n.stop(n.slots) }

// nodeKey names a node of the config file, also in the log.
func nodeKey(c *conf.NodeConfig) string { return fmt.Sprintf("[%s]-%d", c.APIHost, c.NodeID) }

// warnOrphanSpools logs spool folders that still hold v3 traffic batches but
// belong to no configured node (ApiHost or NodeID changed). Nothing sends
// from them, so their traffic would otherwise sit there unnoticed.
func warnOrphanSpools(nodes []conf.NodeConfig) {
	inUse := make(map[string][]string)
	for _, n := range nodes {
		if n.SpoolDir != "" {
			base := filepath.Dir(n.SpoolDir)
			inUse[base] = append(inUse[base], n.SpoolDir)
		}
	}
	for base, dirs := range inUse {
		orphans, err := spool.Orphans(base, dirs)
		if err != nil {
			log.WithError(err).Warn("Check traffic spool folders failed")
			continue
		}
		for _, o := range orphans {
			log.Warnf("%s holds %d v3 traffic batches but no configured node uses it (did ApiHost or NodeID change?). "+
				"Nothing sends them from there: if they belong to a node of this panel, move the files in its pending folder "+
				"into that node's pending folder under %s, unless they were cut more than 30 days ago (or more than the panel's "+
				"RELAYLINX_NODE_RETENTION_DAYS, if that is less): the panel may have counted them and forgotten it", o.Dir, o.Batches, base)
		}
	}
}

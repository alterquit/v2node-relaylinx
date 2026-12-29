package dispatcher

import (
	"io"
	"sync"
	"sync/atomic"

	"github.com/xtls/xray-core/common"
	"github.com/xtls/xray-core/common/buf"
	"github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/proxy"
)

// ManagedWriter wraps the inbound side of a user's link so that removing the
// user from the panel can tear the connection down immediately.
type ManagedWriter struct {
	writer  buf.Writer
	manager *LinkManager
	// killed is set when the user is removed. Writes fail from then on, which
	// is what actually ends the connection: closing the inner writer alone is
	// a no-op for several inbounds (e.g. VLESS), and interrupting only the
	// uplink let downloads keep streaming after the user was deleted.
	killed atomic.Bool
	// conn is the customer's own connection, for a link that runs directly on
	// it. The kernel may copy a VLESS Vision download into that connection past
	// this writer, and then only closing it ends the download.
	conn net.Conn
}

func (w *ManagedWriter) WriteMultiBuffer(mb buf.MultiBuffer) error {
	if w.killed.Load() {
		buf.ReleaseMulti(mb)
		return io.ErrClosedPipe
	}
	return w.writer.WriteMultiBuffer(mb)
}

func (w *ManagedWriter) Close() error {
	w.manager.RemoveWriter(w)
	return common.Close(w.writer)
}

// LinkManager tracks the live links of one user.
//
// Xray-core v26.11.9 (the stable release) has no per-account cancellation
// context, so v2node tracks links for every protocol itself. A removed user's
// connections are closed by UnregisterUser instead of lingering until they
// go idle.
type LinkManager struct {
	user   *protocol.MemoryUser
	links  map[*ManagedWriter][]buf.Reader
	mu     sync.Mutex
	closed bool
}

func (d *DefaultDispatcher) RegisterUser(user *protocol.MemoryUser) {
	manager := &LinkManager{user: user}
	if old, ok := d.linkManagers.Swap(user.Email, manager); ok {
		old.(*LinkManager).CloseAll()
	}
}

func (d *DefaultDispatcher) UnregisterUser(email string) {
	if old, ok := d.linkManagers.LoadAndDelete(email); ok {
		old.(*LinkManager).CloseAll()
	}
}

// trackLink registers the link with the user's manager. readers are the pipe
// ends to interrupt when the user is removed (both directions where the link
// has them). It returns false when the user is no longer registered (removed,
// or replaced by a newer account object with the same email), in which case
// the caller must drop the link.
func (d *DefaultDispatcher) trackLink(user *protocol.MemoryUser, conn net.Conn, writer buf.Writer, readers ...buf.Reader) (buf.Writer, bool) {
	value, ok := d.linkManagers.Load(user.Email)
	if !ok {
		return writer, false
	}
	manager := value.(*LinkManager)
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if manager.closed || manager.user != user {
		return writer, false
	}
	if manager.links == nil {
		manager.links = make(map[*ManagedWriter][]buf.Reader)
	}
	managed := &ManagedWriter{writer: writer, manager: manager, conn: conn}
	manager.links[managed] = readers
	return managed, true
}

func (m *LinkManager) RemoveWriter(writer *ManagedWriter) {
	m.mu.Lock()
	if !m.closed {
		delete(m.links, writer)
	}
	m.mu.Unlock()
}

func (m *LinkManager) CloseAll() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	links := m.links
	m.links = nil
	m.mu.Unlock()

	for w, readers := range links {
		w.killed.Store(true)
		common.Close(w.writer)
		for _, r := range readers {
			common.Interrupt(r)
		}
		if w.conn != nil {
			// The TCP connection below TLS: closing the TLS one waits for the
			// kernel's copy. Some transports take a moment to say goodbye.
			raw, _, _ := proxy.UnwrapRawConn(w.conn)
			go raw.Close()
		}
	}
}

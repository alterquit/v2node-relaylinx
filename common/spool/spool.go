// Package spool keeps v3 traffic batches on disk until the panel has accepted
// them. A report that failed, or whose answer was lost, is resent later with
// the same batch id instead of being dropped; the panel counts a batch id once.
//
// Layout of one node's spool directory:
//
//	pending/<created>-<batch id>.json             waiting for the panel
//	dead-letter/<created>-<batch id>.json         set aside, never sent again
//	dead-letter/<created>-<batch id>.json.reason  why it was set aside
//
// <created> is the time the batch was cut, in Unix nanoseconds padded to 20
// digits, so sorting the names sorts the batches oldest first. A batch file
// is written once (temporary file, fsync, rename) and never changed.
package spool

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// MaxAge is how long a batch is resent before it is set aside. The panel
	// remembers batch ids for 30 days and would count a later resend again,
	// so this stays well inside that.
	MaxAge = 7 * 24 * time.Hour

	// Format is the version of the batch file layout.
	Format = 1

	// MaxIDLength is the longest batch id the panel accepts.
	MaxIDLength = 64

	pendingDir = "pending"
	deadDir    = "dead-letter"
	tmpMarker  = ".tmp-"
)

// fileIDPattern is the panel's batch id pattern without ':', which is not
// allowed in Windows file names. Ids made by NewID and Split always match.
var fileIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{15,63}$`)

var nameRe = regexp.MustCompile(`^([0-9]{20})-([A-Za-z0-9][A-Za-z0-9._-]{15,63})\.json$`)

// Entry is one user's traffic in a batch, in bytes, before the node's rate.
type Entry struct {
	UserID int   `json:"user_id"`
	U      int64 `json:"u"`
	D      int64 `json:"d"`
}

// Batch is one traffic report as stored on disk. Panel and NodeID only record
// where the batch belongs (for whoever reads a dead letter); they are not sent.
type Batch struct {
	Format      int     `json:"format"`
	ID          string  `json:"batch_id"`
	GeneratedAt int64   `json:"generated_at"`
	Panel       string  `json:"panel,omitempty"`
	NodeID      int     `json:"node_id,omitempty"`
	Traffic     []Entry `json:"traffic"`
}

// Totals returns the number of entries and the bytes up and down in b.
func (b *Batch) Totals() (users int, up, down int64) {
	for _, e := range b.Traffic {
		up += e.U
		down += e.D
	}
	return len(b.Traffic), up, down
}

// Item is a batch file in the pending folder.
type Item struct {
	Name    string
	ID      string
	Created time.Time
	Size    int64
}

// Spool is one node's spool directory.
type Spool struct {
	dir   string
	mu    sync.Mutex // serialises changes to the folder
	drain sync.Mutex // held by whoever is sending this spool's batches
}

var (
	openMu sync.Mutex
	opened = map[string]*Spool{}
)

// Open returns the spool in dir, creating it if needed. Every caller in the
// process gets the same *Spool for the same directory, so a node controller
// that is being replaced during a reload and its successor never send the
// same batches at the same time.
func Open(dir string) (*Spool, error) {
	return open(dir, true)
}

// OpenExisting is Open for a spool that may not exist. It creates nothing and
// returns nil, nil when dir has no pending folder.
func OpenExisting(dir string) (*Spool, error) {
	return open(dir, false)
}

func open(dir string, create bool) (*Spool, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("spool directory is not set")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	openMu.Lock()
	defer openMu.Unlock()
	if s, ok := opened[abs]; ok {
		return s, nil
	}
	s, err := load(abs, create)
	if err != nil || s == nil {
		return nil, err
	}
	opened[abs] = s
	return s, nil
}

// load opens the spool without the per-process registry. Tests use it to
// simulate a restart.
func load(abs string, create bool) (*Spool, error) {
	pending := filepath.Join(abs, pendingDir)
	if !create {
		if _, err := os.Stat(pending); errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		} else if err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(pending, 0o700); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(abs, deadDir), 0o700); err != nil {
		return nil, err
	}
	s := &Spool{dir: abs}
	if err := s.cleanup(); err != nil {
		return nil, err
	}
	return s, nil
}

// cleanup repairs what a crash can leave behind:
//
//   - Temporary files. A batch is only sent after its file has been renamed
//     into place, so a temporary file was never sent and its traffic was
//     never counted as stored; it is removed.
//   - A split that did not finish (see Replace). When both halves of a
//     batch exist the split was complete and the original goes; when only
//     the first half exists the split is undone and the original is kept.
func (s *Spool) cleanup() error {
	dir := filepath.Join(s.dir, pendingDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	names := make(map[string]bool, len(entries))
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") && strings.Contains(name, tmpMarker) {
			_ = os.Remove(filepath.Join(dir, name))
			continue
		}
		names[name] = true
	}
	for name := range names {
		it, ok := parseName(name)
		if !ok {
			continue
		}
		prefix := name[:20] + "-" + it.ID
		first, second := prefix+"-1.json", prefix+"-2.json"
		switch {
		case names[first] && names[second]:
			_ = os.Remove(filepath.Join(dir, name))
		case names[first]:
			_ = os.Remove(filepath.Join(dir, first))
		}
	}
	return nil
}

// Dir is the spool's directory.
func (s *Spool) Dir() string { return s.dir }

// DeadLetterDir is where set-aside batches go.
func (s *Spool) DeadLetterDir() string { return filepath.Join(s.dir, deadDir) }

// Add writes b to the pending folder. Once Add returns nil the batch is on
// disk and stays there until Remove, Replace or DeadLetter.
func (s *Spool) Add(b Batch) (Item, error) {
	return s.addAt(b, time.Now())
}

func (s *Spool) addAt(b Batch, created time.Time) (Item, error) {
	if !fileIDPattern.MatchString(b.ID) {
		return Item{}, fmt.Errorf("invalid batch id %q", b.ID)
	}
	if b.Format == 0 {
		b.Format = Format
	}
	if b.Traffic == nil {
		b.Traffic = []Entry{}
	}
	data, err := json.Marshal(b)
	if err != nil {
		return Item{}, err
	}
	nanos := created.UnixNano()
	if nanos < 0 {
		nanos = 0
	}
	name := fmt.Sprintf("%020d-%s.json", nanos, b.ID)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := writeAtomic(filepath.Join(s.dir, pendingDir), name, data); err != nil {
		return Item{}, err
	}
	return Item{Name: name, ID: b.ID, Created: time.Unix(0, nanos), Size: int64(len(data))}, nil
}

// writeAtomic writes data to a temporary file in dir, syncs it and renames it
// to name, so a reader (or a crash) never sees a half-written batch.
func writeAtomic(dir, name string, data []byte) (err error) {
	tmp, err := os.CreateTemp(dir, "."+name+tmpMarker+"*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if _, err = tmp.Write(data); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	if err = os.Rename(tmpName, filepath.Join(dir, name)); err != nil {
		return err
	}
	syncDir(dir)
	return nil
}

// syncDir makes a rename durable. Best effort: not every platform can sync a
// directory (Windows cannot), and the rename itself has already happened.
func syncDir(dir string) {
	if f, err := os.Open(dir); err == nil {
		_ = f.Sync()
		_ = f.Close()
	}
}

func parseName(name string) (Item, bool) {
	m := nameRe.FindStringSubmatch(name)
	if m == nil {
		return Item{}, false
	}
	nanos, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return Item{}, false
	}
	return Item{Name: name, ID: m[2], Created: time.Unix(0, nanos)}, true
}

// List returns the pending batches, oldest first.
func (s *Spool) List() ([]Item, error) {
	// os.ReadDir sorts by name, which sorts by creation time.
	entries, err := os.ReadDir(filepath.Join(s.dir, pendingDir))
	if err != nil {
		return nil, err
	}
	items := make([]Item, 0, len(entries))
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		it, ok := parseName(e.Name())
		if !ok {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue // removed meanwhile
		}
		it.Size = info.Size()
		items = append(items, it)
	}
	return items, nil
}

// Load reads a pending batch. An error wrapping fs.ErrNotExist means the
// batch has been handled meanwhile; any other error means the file is
// unusable.
func (s *Spool) Load(it Item) (*Batch, error) {
	b, err := readBatch(filepath.Join(s.dir, pendingDir, it.Name))
	if err != nil {
		return nil, err
	}
	if b.ID != it.ID {
		return nil, fmt.Errorf("%s holds batch id %q", it.Name, b.ID)
	}
	return b, nil
}

func readBatch(path string) (*Batch, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var b Batch
	if err := json.Unmarshal(data, &b); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Base(path), err)
	}
	if b.Format != Format {
		return nil, fmt.Errorf("%s: unsupported format %d", filepath.Base(path), b.Format)
	}
	if b.Traffic == nil {
		return nil, fmt.Errorf("%s: no traffic list", filepath.Base(path))
	}
	return &b, nil
}

// Remove deletes a batch the panel has accepted. A batch that is already gone
// is not an error.
func (s *Spool) Remove(it Item) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := os.Remove(filepath.Join(s.dir, pendingDir, it.Name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// DeadLetter moves a batch to the dead-letter folder, next to a .reason file
// saying why. Dead letters are never sent again and never deleted by v2node;
// an operator decides what happens to them. It returns the new path, or ""
// when the batch was already gone.
func (s *Spool) DeadLetter(it Item, reason string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	dead := filepath.Join(s.dir, deadDir)
	if err := os.MkdirAll(dead, 0o700); err != nil {
		return "", err
	}
	dst := filepath.Join(dead, it.Name)
	if err := os.Rename(filepath.Join(s.dir, pendingDir, it.Name), dst); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	note := fmt.Sprintf("%s\nbatch_id: %s\ncut: %s\nset aside: %s\n",
		reason, it.ID, it.Created.UTC().Format(time.RFC3339), time.Now().UTC().Format(time.RFC3339))
	err := os.WriteFile(dst+".reason", []byte(note), 0o600)
	syncDir(dead)
	return dst, err
}

// Replace swaps a batch for parts made by Split, after the panel refused it as
// too large. The parts keep the original's place in the queue. They are
// written before the original is removed; cleanup finishes or undoes a
// Replace that a crash interrupted.
func (s *Spool) Replace(it Item, parts []Batch) error {
	for _, p := range parts {
		if _, err := s.addAt(p, it.Created); err != nil {
			return err
		}
	}
	return s.Remove(it)
}

// Split cuts b into two halves for a panel that refused it as too large. The
// halves get ids derived from b's id ("<id>-1" and "<id>-2"): splitting the
// same batch again gives the same ids and the same contents, which the panel
// treats as duplicates rather than counting twice. ok is false when b cannot
// be split any further.
func Split(b *Batch) (parts []Batch, ok bool) {
	if len(b.Traffic) < 2 || len(b.ID)+2 > MaxIDLength {
		return nil, false
	}
	mid := len(b.Traffic) / 2
	half := func(suffix string, t []Entry) Batch {
		c := *b
		c.ID = b.ID + suffix
		c.Traffic = append([]Entry(nil), t...)
		return c
	}
	return []Batch{half("-1", b.Traffic[:mid]), half("-2", b.Traffic[mid:])}, true
}

// TryLockDrain takes the right to send this spool's batches. It returns false
// while someone else is sending them.
func (s *Spool) TryLockDrain() bool { return s.drain.TryLock() }

// UnlockDrain gives that right back.
func (s *Spool) UnlockDrain() { s.drain.Unlock() }

// Overdue sorts items (oldest first) into those to set aside and those to
// keep: expired holds the batches older than MaxAge at now; overSize holds the
// oldest of the rest while their total size is above maxBytes (0 means no
// limit).
func Overdue(items []Item, now time.Time, maxBytes int64) (expired, overSize, keep []Item) {
	var total int64
	for _, it := range items {
		if now.Sub(it.Created) > MaxAge {
			expired = append(expired, it)
			continue
		}
		keep = append(keep, it)
		total += it.Size
	}
	for maxBytes > 0 && total > maxBytes && len(keep) > 0 {
		total -= keep[0].Size
		overSize = append(overSize, keep[0])
		keep = keep[1:]
	}
	return expired, overSize, keep
}

// Orphan is a spool directory that still holds batches but belongs to no
// configured node.
type Orphan struct {
	Dir     string
	Batches int
}

// Orphans lists the spool directories under base that still hold pending
// batches but are not in inUse, for example after ApiHost or NodeID changed.
// Nothing ever sends from such a directory.
func Orphans(base string, inUse []string) ([]Orphan, error) {
	entries, err := os.ReadDir(base)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	used := make(map[string]bool, len(inUse))
	for _, d := range inUse {
		if abs, err := filepath.Abs(d); err == nil {
			used[abs] = true
		}
	}
	var out []Orphan
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir, err := filepath.Abs(filepath.Join(base, e.Name()))
		if err != nil || used[dir] {
			continue
		}
		pending, err := os.ReadDir(filepath.Join(dir, pendingDir))
		if err != nil {
			continue
		}
		n := 0
		for _, p := range pending {
			if _, ok := parseName(p.Name()); ok {
				n++
			}
		}
		if n > 0 {
			out = append(out, Orphan{Dir: dir, Batches: n})
		}
	}
	return out, nil
}

// NewID returns a random batch id: a version 4 UUID (122 random bits).
func NewID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32], nil
}

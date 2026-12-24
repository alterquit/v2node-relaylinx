package spool

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func testBatch(t *testing.T, entries ...Entry) Batch {
	t.Helper()
	id, err := NewID()
	if err != nil {
		t.Fatal(err)
	}
	if entries == nil {
		entries = []Entry{{UserID: 1, U: 10, D: 20}}
	}
	return Batch{ID: id, GeneratedAt: time.Now().Unix(), Panel: "https://panel.example.com", NodeID: 3, Traffic: entries}
}

func openTemp(t *testing.T) *Spool {
	t.Helper()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// addAt writes b as if it had been cut at created.
func (s *Spool) addAt(b Batch, created time.Time) (Item, error) {
	it, data, err := encode(b, created)
	if err != nil {
		return Item{}, err
	}
	return it, writeAtomic(filepath.Join(s.dir, pendingDir), it.Name, data)
}

func pendingNames(t *testing.T, s *Spool) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(s.Dir(), pendingDir))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestNewID(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 1000; i++ {
		id, err := NewID()
		if err != nil {
			t.Fatal(err)
		}
		if len(id) != 36 || !fileIDPattern.MatchString(id) || id[14] != '4' {
			t.Fatalf("bad id %q", id)
		}
		if seen[id] {
			t.Fatalf("duplicate id %q", id)
		}
		seen[id] = true
	}
}

func TestAddListLoadRemove(t *testing.T) {
	s := openTemp(t)
	base := time.Now().Add(-time.Hour)
	var want []string
	for i := 0; i < 3; i++ {
		b := testBatch(t, Entry{UserID: i + 1, U: int64(i), D: int64(2 * i)})
		// Added out of order on purpose: List must sort by creation time.
		it, err := s.addAt(b, base.Add(time.Duration(2-i)*time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		want = append([]string{it.ID}, want...)
	}
	items, err := s.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 {
		t.Fatalf("want 3 items, got %d", len(items))
	}
	for i, it := range items {
		if it.ID != want[i] {
			t.Fatalf("item %d: id %s, want %s (oldest first)", i, it.ID, want[i])
		}
		if it.Size <= 0 {
			t.Fatalf("item %d has no size", i)
		}
		b, err := s.Load(it)
		if err != nil {
			t.Fatal(err)
		}
		if b.ID != it.ID || b.Format != Format || len(b.Traffic) != 1 || b.NodeID != 3 {
			t.Fatalf("loaded %+v", b)
		}
	}
	if err := s.Remove(items[0]); err != nil {
		t.Fatal(err)
	}
	if err := s.Remove(items[0]); err != nil {
		t.Fatalf("removing a removed batch must not fail: %v", err)
	}
	if items, _ = s.List(); len(items) != 2 {
		t.Fatalf("want 2 left, got %d", len(items))
	}
	if info, err := os.Stat(filepath.Join(s.Dir(), pendingDir, items[0].Name)); err != nil || info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("batch file must be private: %v %v", info.Mode(), err)
	}
}

func TestAddRejectsBadID(t *testing.T) {
	s := openTemp(t)
	for _, id := range []string{"", "short", "has:colon-0123456789", "../../etc/passwd-0123456789", strings.Repeat("a", 65)} {
		if _, err := s.Add(Batch{ID: id}); err == nil {
			t.Fatalf("id %q accepted", id)
		}
	}
	if names := pendingNames(t, s); len(names) != 0 {
		t.Fatalf("files written for bad ids: %v", names)
	}
}

func TestOpenSharesInstance(t *testing.T) {
	dir := t.TempDir()
	a, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Open(filepath.Join(dir, ".", ""))
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Fatal("Open must return the same spool for the same directory")
	}
	if !a.TryLockDrain() {
		t.Fatal("first TryLockDrain must succeed")
	}
	if b.TryLockDrain() {
		t.Fatal("second TryLockDrain must fail while the first holds it")
	}
	a.UnlockDrain()
}

func TestOpenExistingCreatesNothing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "node")
	s, err := OpenExisting(dir)
	if err != nil || s != nil {
		t.Fatalf("want nil, nil for a missing spool, got %v %v", s, err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("OpenExisting must not create the directory")
	}
	if _, err := Open(dir); err != nil {
		t.Fatal(err)
	}
	if s, err := OpenExisting(dir); err != nil || s == nil {
		t.Fatalf("existing spool not found: %v", err)
	}
}

// A new process (load without the registry) sees the batches of the last one.
func TestRestartKeepsBatches(t *testing.T) {
	dir := t.TempDir()
	s1, err := load(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	b := testBatch(t)
	if _, err := s1.Add(b); err != nil {
		t.Fatal(err)
	}
	s2, err := load(dir, false)
	if err != nil || s2 == nil {
		t.Fatalf("reopen: %v", err)
	}
	items, err := s2.List()
	if err != nil || len(items) != 1 || items[0].ID != b.ID {
		t.Fatalf("after restart: %v %+v", err, items)
	}
	got, err := s2.Load(items[0])
	if err != nil || got.Traffic[0] != b.Traffic[0] || got.GeneratedAt != b.GeneratedAt {
		t.Fatalf("content changed across restart: %v %+v", err, got)
	}
}

// A crash during a write leaves only a temporary file: List never shows it
// (it was never sent) and the next start removes it.
func TestCrashLeftoversIgnoredAndRemoved(t *testing.T) {
	dir := t.TempDir()
	s, err := load(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	good := testBatch(t)
	if _, err := s.Add(good); err != nil {
		t.Fatal(err)
	}
	pending := filepath.Join(dir, pendingDir)
	half := filepath.Join(pending, ".00000000000000000001-0f8b2c7e-5d0a-4c1e-9d55-3b8f9c2a1e77.json"+tmpMarker+"123")
	if err := os.WriteFile(half, []byte(`{"format":1,"batch_id":"0f8b2c7e`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pending, "notes.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	items, err := s.List()
	if err != nil || len(items) != 1 || items[0].ID != good.ID {
		t.Fatalf("temporary or foreign file listed: %+v %v", items, err)
	}
	if _, err := load(dir, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(half); !os.IsNotExist(err) {
		t.Fatal("temporary file left by a crash must be removed on start")
	}
	if _, err := os.Stat(filepath.Join(pending, "notes.txt")); err != nil {
		t.Fatal("unrelated files must be left alone")
	}
}

func TestUnreadableBatch(t *testing.T) {
	s := openTemp(t)
	b := testBatch(t)
	it, err := s.Add(b)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Dir(), pendingDir, it.Name), []byte("{garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	var corrupt *CorruptError
	if _, err := s.Load(it); !errors.As(err, &corrupt) {
		t.Fatalf("a corrupt file must give a CorruptError, got %v", err)
	}
	// A failing read (here: a folder) is not the batch's fault.
	if err := os.Mkdir(filepath.Join(s.Dir(), pendingDir, "dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Load(Item{Name: "dir", ID: it.ID}); err == nil || errors.As(err, &corrupt) {
		t.Fatalf("an unreadable file must not count as corrupt, got %v", err)
	}
	if err := s.Remove(it); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Load(it); !os.IsNotExist(err) {
		t.Fatalf("missing file must give NotExist, got %v", err)
	}
}

func TestDeadLetter(t *testing.T) {
	s := openTemp(t)
	it, err := s.Add(testBatch(t))
	if err != nil {
		t.Fatal(err)
	}
	dst, err := s.DeadLetter(it, "panel answered 409 batch_conflict")
	if err != nil {
		t.Fatal(err)
	}
	if dst != filepath.Join(s.DeadLetterDir(), it.Name) {
		t.Fatalf("dead letter path %s", dst)
	}
	if items, _ := s.List(); len(items) != 0 {
		t.Fatal("dead letter still pending")
	}
	data, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := decode(data); err != nil || b.ID != it.ID {
		t.Fatalf("dead letter content: %v", err)
	}
	reason, err := os.ReadFile(dst + ".reason")
	if err != nil || !strings.Contains(string(reason), "batch_conflict") || !strings.Contains(string(reason), it.ID) {
		t.Fatalf("reason file: %q %v", reason, err)
	}
	if dst, err := s.DeadLetter(it, "again"); err != nil || dst != "" {
		t.Fatalf("dead-lettering a gone batch must be a no-op: %q %v", dst, err)
	}
}

func TestOverdue(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	items := []Item{
		{ID: "old", Created: now.Add(-MaxAge - time.Minute), Size: 100},
		{ID: "a", Created: now.Add(-48 * time.Hour), Size: 100},
		{ID: "b", Created: now.Add(-time.Hour), Size: 100},
		{ID: "c", Created: now, Size: 100},
	}
	at := func(now time.Time) func(Item) time.Duration {
		return func(it Item) time.Duration { return now.Sub(it.Created) }
	}
	expired, over, keep := Overdue(items, at(now), 250)
	if len(expired) != 1 || expired[0].ID != "old" {
		t.Fatalf("expired %+v", expired)
	}
	if len(over) != 1 || over[0].ID != "a" {
		t.Fatalf("over size must drop the oldest first: %+v", over)
	}
	if len(keep) != 2 || keep[0].ID != "b" || keep[1].ID != "c" {
		t.Fatalf("keep %+v", keep)
	}
	if _, over, keep := Overdue(items, at(now), 0); len(over) != 0 || len(keep) != 3 {
		t.Fatal("0 must mean no size limit")
	}
	if expired, _, _ := Overdue(items[1:2], at(now.Add(5*24*time.Hour)), 0); len(expired) != 0 {
		t.Fatal("a 7-day-old batch is not expired yet")
	}
	if expired, _, _ := Overdue(items[1:2], at(now.Add(5*24*time.Hour+time.Second)), 0); len(expired) != 1 {
		t.Fatal("past 7 days the batch expires")
	}
}

func TestSplitDeterministic(t *testing.T) {
	b := testBatch(t, Entry{1, 1, 1}, Entry{2, 2, 2}, Entry{3, 3, 3})
	p1, ok := Split(&b)
	if !ok || len(p1) != 2 {
		t.Fatal("split failed")
	}
	p2, _ := Split(&b)
	for i := range p1 {
		if p1[i].ID != p2[i].ID || len(p1[i].Traffic) != len(p2[i].Traffic) {
			t.Fatal("splitting twice must give the same parts")
		}
		if p1[i].ID == b.ID || !strings.HasPrefix(p1[i].ID, b.ID) {
			t.Fatalf("part id %s", p1[i].ID)
		}
		if p1[i].GeneratedAt != b.GeneratedAt {
			t.Fatal("parts keep generated_at")
		}
	}
	if len(p1[0].Traffic)+len(p1[1].Traffic) != 3 || p1[0].Traffic[0].UserID != 1 || p1[1].Traffic[len(p1[1].Traffic)-1].UserID != 3 {
		t.Fatalf("parts %+v", p1)
	}
	p1[0].Traffic[0].U = 99
	if b.Traffic[0].U != 1 {
		t.Fatal("parts must not share the original's entries")
	}
	one := testBatch(t)
	if _, ok := Split(&one); ok {
		t.Fatal("a single entry cannot be split")
	}
	long := testBatch(t, Entry{1, 1, 1}, Entry{2, 2, 2})
	long.ID = strings.Repeat("a", 63)
	if _, ok := Split(&long); ok {
		t.Fatal("ids must stay within 64 characters")
	}
}

func TestReplaceKeepsPlace(t *testing.T) {
	s := openTemp(t)
	base := time.Now().Add(-time.Hour)
	first, _ := s.addAt(testBatch(t, Entry{1, 1, 1}, Entry{2, 2, 2}), base)
	second, _ := s.addAt(testBatch(t), base.Add(time.Minute))
	b, err := s.Load(first)
	if err != nil {
		t.Fatal(err)
	}
	parts, _ := Split(b)
	if err := s.Replace(first, parts); err != nil {
		t.Fatal(err)
	}
	items, _ := s.List()
	if len(items) != 3 || items[0].ID != parts[0].ID || items[1].ID != parts[1].ID || items[2].ID != second.ID {
		t.Fatalf("parts must take the original's place: %+v", items)
	}
}

// Replace writes the parts, then removes the original. On restart, a split
// with both parts on disk is finished; one with only the first part is undone.
func TestCleanupInterruptedSplit(t *testing.T) {
	dir := t.TempDir()
	s, _ := load(dir, true)
	at := time.Now().Add(-time.Hour)
	complete, _ := s.addAt(testBatch(t, Entry{1, 1, 1}, Entry{2, 2, 2}), at)
	cb, _ := s.Load(complete)
	cparts, _ := Split(cb)
	for _, p := range cparts {
		s.addAt(p, at)
	}
	partial, _ := s.addAt(testBatch(t, Entry{3, 3, 3}, Entry{4, 4, 4}), at.Add(time.Minute))
	pb, _ := s.Load(partial)
	pparts, _ := Split(pb)
	s.addAt(pparts[0], at.Add(time.Minute))

	s2, err := load(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	items, _ := s2.List()
	var ids []string
	for _, it := range items {
		ids = append(ids, it.ID)
	}
	want := []string{cparts[0].ID, cparts[1].ID, partial.ID}
	if strings.Join(ids, ",") != strings.Join(want, ",") {
		t.Fatalf("after cleanup got %v, want %v", ids, want)
	}
}

// While the disk takes nothing (here: the folder cannot be created), batches
// stay in memory with their ids, are listed and loaded like any other, and go
// to disk as soon as it works again.
func TestMemoryWhileTheDiskFails(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "spool")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(filepath.Join(blocker, "node"))
	if err != nil {
		t.Fatal(err)
	}
	b := testBatch(t, Entry{1, 1, 1}, Entry{2, 2, 2})
	it, err := s.Add(b)
	if !errors.Is(err, ErrInMemory) || !it.InMemory {
		t.Fatalf("want the batch kept in memory, got %v %+v", err, it)
	}
	items, err := s.List()
	if err != nil || len(items) != 1 || items[0].ID != b.ID {
		t.Fatalf("list %+v %v", items, err)
	}
	if got, err := s.Load(items[0]); err != nil || got.ID != b.ID || len(got.Traffic) != 2 {
		t.Fatalf("load %+v %v", got, err)
	}
	if Unsaved() < 1 {
		t.Fatal("an unsaved batch must be counted")
	}
	if s.Persist() == nil {
		t.Fatal("Persist must report that the disk still fails")
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	if err := s.Persist(); err != nil {
		t.Fatal(err)
	}
	if names := pendingNames(t, s); len(names) != 1 || names[0] != it.Name {
		t.Fatalf("after Persist: %v", names)
	}
	if items, _ := s.List(); len(items) != 1 || items[0].InMemory {
		t.Fatalf("listed twice or still in memory: %+v", items)
	}
	restarted, _ := load(s.Dir(), false)
	if items, _ := restarted.List(); len(items) != 1 || items[0].ID != b.ID {
		t.Fatalf("not on disk after Persist: %+v", items)
	}
}

func TestMemoryIsBounded(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "spool")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s, _ := load(filepath.Join(blocker, "node"), true)
	for i := 0; i < MaxInMemory; i++ {
		if _, err := s.Add(testBatch(t)); !errors.Is(err, ErrInMemory) {
			t.Fatal(err)
		}
	}
	if _, err := s.Add(testBatch(t)); err == nil || errors.Is(err, ErrInMemory) {
		t.Fatalf("past the limit the caller must keep the traffic, got %v", err)
	}
}

// An existing folder that others can read is closed: batches name customers.
func TestFoldersArePrivate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "node")
	if err := os.MkdirAll(filepath.Join(dir, pendingDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{dir, filepath.Join(dir, pendingDir), filepath.Join(dir, deadDir)} {
		if fi, err := os.Stat(d); err != nil || fi.Mode().Perm() != 0o700 {
			t.Fatalf("%s: %v %v", d, fi.Mode(), err)
		}
	}
}

func TestOrphans(t *testing.T) {
	base := t.TempDir()
	used, _ := Open(filepath.Join(base, "panel.example.com-1"))
	used.Add(testBatch(t))
	old, _ := Open(filepath.Join(base, "old.example.com-1"))
	old.Add(testBatch(t))
	old.Add(testBatch(t))
	empty, _ := Open(filepath.Join(base, "empty.example.com-2"))
	_ = empty
	got, err := Orphans(base, []string{used.Dir()})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Dir != old.Dir() || got[0].Batches != 2 {
		t.Fatalf("orphans %+v", got)
	}
	if got, err := Orphans(filepath.Join(base, "missing"), nil); err != nil || got != nil {
		t.Fatalf("missing base: %v %v", got, err)
	}
}

func TestConcurrentAdd(t *testing.T) {
	s := openTemp(t)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, _ := NewID()
			if _, err := s.Add(Batch{ID: id, Traffic: []Entry{{UserID: 1, U: 1, D: 1}}}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if items, _ := s.List(); len(items) != 20 {
		t.Fatalf("want 20 batches, got %d", len(items))
	}
}

func TestTotals(t *testing.T) {
	b := testBatch(t, Entry{1, 10, 20}, Entry{2, 1, 2})
	if n, up, down := b.Totals(); n != 2 || up != 11 || down != 22 {
		t.Fatalf("totals %d %d %d", n, up, down)
	}
}

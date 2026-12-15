package conf

import (
	"fmt"
	"path/filepath"
	"time"

	"github.com/fsnotify/fsnotify"
	log "github.com/sirupsen/logrus"
)

// Watch calls reload after the config file changes.
//
// The directory is watched rather than the file itself: editors and the
// install script replace the file (write to a temp file, then rename), which
// silently ended a watch placed on the old inode. Bursts of events are
// debounced into a single reload, and the file is only read by the reload
// itself (the old watcher also re-parsed it here, racing with the main
// goroutine on the shared *Conf).
func (p *Conf) Watch(filePath string, reload func()) error {
	abs, err := filepath.Abs(filePath)
	if err != nil {
		return fmt.Errorf("resolve config path error: %s", err)
	}
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("new watcher error: %s", err)
	}
	if err := watcher.Add(filepath.Dir(abs)); err != nil {
		watcher.Close()
		return fmt.Errorf("watch file error: %s", err)
	}
	const debounce = 3 * time.Second
	go func() {
		defer watcher.Close()
		var timer *time.Timer
		var fire <-chan time.Time
		for {
			select {
			case e, ok := <-watcher.Events:
				if !ok {
					return
				}
				if filepath.Clean(e.Name) != abs || e.Has(fsnotify.Chmod) && !e.Has(fsnotify.Write) {
					continue
				}
				if timer == nil {
					timer = time.NewTimer(debounce)
				} else {
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					timer.Reset(debounce)
				}
				fire = timer.C
			case <-fire:
				fire = nil
				log.Info("Config file changed, reloading")
				reload()
			case err, ok := <-watcher.Errors:
				if !ok {
					return
				}
				log.WithError(err).Warn("Config file watcher error")
			}
		}
	}()
	return nil
}

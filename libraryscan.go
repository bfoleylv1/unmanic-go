package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"
)

// libraryLoop periodically verifies that fulfilled items still exist on disk.
// It is deliberately conservative: a large burst of "missing" files usually
// means the library disk is not mounted, so it refuses to re-download the whole
// library in that case.
func libraryLoop(ctx context.Context) {
	// Small initial delay so a restart does not immediately hit the media disks.
	select {
	case <-ctx.Done():
		return
	case <-time.After(2 * time.Minute):
	}
	for {
		mins := cfg().LibraryScanMinutes
		if mins <= 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(10 * time.Minute):
			}
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(mins) * time.Minute):
		}
		if cfg().Paused {
			continue
		}
		libraryScanOnce(ctx)
	}
}

// libraryScanOnce returns (checked, requeued). Missing files are put back into
// the wanted queue and their old grabs are retired so the same release is
// allowed again. Bad releases stay blacklisted.
func libraryScanOnce(ctx context.Context) (int, int) {
	rows, err := db.Query(`SELECT ` + wantedCols + ` FROM wanted_items
		WHERE status='fulfilled' ORDER BY id`)
	if err != nil {
		log.Printf("library scan: query failed: %v", err)
		return 0, 0
	}
	var items []*WantedItem
	for rows.Next() {
		w, err := scanWanted(rows)
		if err != nil {
			continue
		}
		items = append(items, w)
	}
	rows.Close()
	if len(items) == 0 {
		return 0, 0
	}

	rootOK := map[string]bool{}
	rootChecked := map[string]bool{}
	checkRoot := func(mediaType string) bool {
		mt := normalizeMediaType(mediaType)
		if rootChecked[mt] {
			return rootOK[mt]
		}
		rootChecked[mt] = true
		root := libraryRoot(mt)
		st, err := os.Stat(root)
		ok := err == nil && st.IsDir()
		rootOK[mt] = ok
		if !ok {
			addActivity("system", "warn",
				fmt.Sprintf("Library root unavailable for %s: %s (disk not mounted?)", mt, root), 0)
		}
		return ok
	}

	var missing []*WantedItem
	for _, w := range items {
		if ctx.Err() != nil {
			break
		}
		if !checkRoot(w.MediaType) {
			continue
		}
		dest := computeDest(w)
		st, err := os.Stat(dest)
		if err == nil && st.Size() > 0 {
			continue
		}
		missing = append(missing, w)
	}
	if len(missing) == 0 {
		return len(items), 0
	}

	// If more than 25% of a non-trivial library vanished at once, assume the
	// mount is gone instead of re-downloading everything.
	if len(missing) > 3 && len(missing)*4 > len(items) {
		addActivity("system", "warn", fmt.Sprintf(
			"Library scan: %d/%d files missing — not re-queueing (possible unmounted disk)",
			len(missing), len(items)), 0)
		log.Printf("library scan: %d/%d missing, refusing mass re-queue", len(missing), len(items))
		return len(items), 0
	}

	now := time.Now()
	for _, w := range missing {
		// Retire old grabs for this item so its release is grabbable again.
		// 'failed' rows are untouched, keeping genuinely bad releases blocked.
		db.Exec(`UPDATE grab_history SET status='missing', updated_at=? WHERE wanted_id=?`, now, w.ID)
		db.Exec(`UPDATE wanted_items SET status='wanted', retry_count=0, next_search_at=?, updated_at=? WHERE id=?`,
			now, now, w.ID)
		addActivity("wanted", "warn", fmt.Sprintf("Missing file re-queued: %s (%s)", wantedLabel(w), computeDest(w)), w.ID)
	}
	log.Printf("library scan: %d/%d missing, re-queued %d", len(missing), len(items), len(missing))
	select {
	case searchTrigger <- struct{}{}:
	default:
	}
	return len(items), len(missing)
}

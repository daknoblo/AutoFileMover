package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/daknoblo/AutoFileMover/internal/mediainfo"
	"github.com/daknoblo/AutoFileMover/internal/store"
)

// destEntry is a file already present in a target folder.
type destEntry struct {
	name string
	size int64
}

// videoExts are the extensions considered "the same episode" for similarity
// matching; subtitles/nfo are only matched on an exact name.
var videoExts = map[string]bool{
	".mkv": true, ".mp4": true, ".avi": true, ".m4v": true,
	".mov": true, ".ts": true, ".wmv": true, ".mpg": true, ".mpeg": true,
}

func isVideo(name string) bool { return videoExts[strings.ToLower(filepath.Ext(name))] }

// sameEpisodeVideo reports whether both names are videos of one episode.
func sameEpisodeVideo(a, b string) bool {
	ep := mediainfo.Episode(a)
	return ep != "" && isVideo(a) && isVideo(b) && mediainfo.Episode(b) == ep
}

// mayReplace reports whether moving a file to dest may delete existing: it has
// to sit in the same folder and either carry the same name or be another release
// of the same episode video.
func mayReplace(dest, existing string) bool {
	if filepath.Dir(dest) != filepath.Dir(existing) {
		return false
	}
	in, old := filepath.Base(dest), filepath.Base(existing)
	return strings.EqualFold(in, old) || sameEpisodeVideo(in, old)
}

// dropStaleOverwrite discards a replace decision that must not delete its
// target, such as a subtitle pointed at a video by an older version.
func dropStaleOverwrite(f *store.File) {
	if f.Overwrite && f.OverwritePath != "" && !mayReplace(f.TargetPath, f.OverwritePath) {
		f.Overwrite, f.OverwritePath = false, ""
	}
}

// detectConflicts scans each move file's destination folder and records a
// FileConflict when an existing file would collide: either the exact same name,
// or the same episode (SxxExx) for a video file. Files the user already chose to
// overwrite, or that are not moving, have their conflict cleared.
func (e *Engine) detectConflicts(files []store.File) {
	dirCache := map[string][]destEntry{}
	for i := range files {
		f := &files[i]
		dropStaleOverwrite(f)
		if f.Done || f.Action != store.FileActionMove || f.TargetPath == "" || f.Overwrite {
			f.Conflict = nil
			continue
		}
		destDir := filepath.Dir(f.TargetPath)
		entries, ok := dirCache[destDir]
		if !ok {
			entries = listDestEntries(destDir)
			dirCache[destDir] = entries
		}
		incoming := filepath.Base(f.TargetPath)
		match := findConflict(incoming, entries)
		if match == nil {
			f.Conflict = nil
			continue
		}
		f.Conflict = &store.FileConflict{
			ExistingName:    match.name,
			ExistingPath:    filepath.Join(destDir, match.name),
			ExistingSize:    match.size,
			ExistingQuality: mediainfo.Parse(match.name).Summary(),
			IncomingQuality: mediainfo.Parse(incoming).Summary(),
		}
	}
}

// findConflict returns the existing entry that collides with incoming: an exact
// (case-insensitive) name match wins; otherwise, for videos only, a video with
// the same episode marker is considered the same content in a different release.
func findConflict(incoming string, entries []destEntry) *destEntry {
	for i := range entries {
		if strings.EqualFold(entries[i].name, incoming) {
			return &entries[i]
		}
	}
	for i := range entries {
		if sameEpisodeVideo(incoming, entries[i].name) {
			return &entries[i]
		}
	}
	return nil
}

// listDestEntries returns the regular files (not sub-directories) of dir.
func listDestEntries(dir string) []destEntry {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	out := make([]destEntry, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		var size int64
		if info, err := e.Info(); err == nil {
			size = info.Size()
		}
		out = append(out, destEntry{name: e.Name(), size: size})
	}
	return out
}

// conflictScanAttempts bounds how often the destination scan is repeated when
// the user keeps changing the plan while it runs. Giving up after a few rounds
// is safe: ApplyPlan re-scans authoritatively before it moves anything.
const conflictScanAttempts = 3

// DetectItemConflicts re-scans the destination folders of an item and records
// the collisions with existing target files. It reads the storage, so it runs as
// a queued job: UI actions that change a target or a per-file plan persist the
// choice immediately and leave this scan to the worker, which keeps the request
// path free of filesystem syscalls that no context can cancel.
//
// The scan runs WITHOUT the item lock. Listing a destination folder stalls for
// exactly as long as the share is busy, and holding the lock across it would
// push every concurrent UI action for that item into the "busy" 409 this queue
// exists to avoid. The result is merged back under the lock, and only if the
// plan still is the one that was scanned — otherwise the scan is redone, which
// also covers the case where a change could not enqueue a job because this one
// was already running.
func (e *Engine) DetectItemConflicts(ctx context.Context, id int64) error {
	for attempt := 0; attempt < conflictScanAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		item, err := e.store.GetItem(ctx, id)
		if err != nil {
			return err
		}
		if item == nil {
			return ErrItemNotFound
		}
		scanned := make([]store.File, len(item.Files))
		copy(scanned, item.Files)
		e.detectConflicts(scanned)

		merged, err := e.mergeConflicts(ctx, id, scanned)
		if err != nil || merged {
			return err
		}
	}
	e.log.Debug("conflict scan kept losing the race with plan changes", "item", id)
	return nil
}

// mergeConflicts copies the scan result onto the item and persists it, but only
// while the stored plan still matches the one that was scanned. It reports false
// when the plan moved on and the scan has to be repeated.
func (e *Engine) mergeConflicts(ctx context.Context, id int64, scanned []store.File) (bool, error) {
	item, release, err := e.lockItemByID(ctx, id)
	if err != nil {
		return false, err
	}
	defer release()

	byPath := make(map[string]*store.File, len(scanned))
	for i := range scanned {
		byPath[scanned[i].RelPath] = &scanned[i]
	}
	for i := range item.Files {
		f := &item.Files[i]
		dropStaleOverwrite(f)
		s, ok := byPath[f.RelPath]
		if !ok || s.Action != f.Action || s.TargetPath != f.TargetPath ||
			s.Done != f.Done || s.Overwrite != f.Overwrite {
			return false, nil
		}
	}
	for i := range item.Files {
		item.Files[i].Conflict = byPath[item.Files[i].RelPath].Conflict
	}
	return true, e.store.UpsertItem(ctx, item)
}

// RejectItem marks an item as rejected without moving anything.
func (e *Engine) RejectItem(ctx context.Context, id int64) error {
	return e.store.UpdateItemStatus(ctx, id, store.StatusRejected, "")
}

// ResolveConflict records the user's decision for a colliding move file:
//   - "replace": delete the existing target file on execution and move the new
//     one in (the new release wins).
//   - "keep": keep the existing target file and drop the incoming duplicate by
//     planning it for deletion from the source.
//
// Either way the conflict is cleared so the plan can be applied.
func (e *Engine) ResolveConflict(ctx context.Context, id int64, relPath, resolution string) error {
	item, release, err := e.lockItemByID(ctx, id)
	if err != nil {
		return err
	}
	defer release()

	idx := -1
	for i := range item.Files {
		if item.Files[i].RelPath == relPath {
			idx = i
			break
		}
	}
	if idx < 0 {
		return ErrFileNotFound
	}
	f := &item.Files[idx]
	if f.Conflict == nil {
		return ErrNoConflict
	}
	// A collision stored by an older version between unrelated kinds of files
	// (subtitle against video) is no reason to delete either of them.
	if !mayReplace(f.TargetPath, f.Conflict.ExistingPath) &&
		(resolution == "replace" || resolution == "keep") {
		f.Conflict = nil
		return e.store.UpsertItem(ctx, item)
	}
	switch resolution {
	case "replace":
		f.Action = store.FileActionMove
		f.Overwrite = true
		f.OverwritePath = f.Conflict.ExistingPath
		f.Conflict = nil
	case "keep":
		f.Action = store.FileActionDelete
		f.TargetPath = ""
		f.Overwrite = false
		f.OverwritePath = ""
		f.Conflict = nil
	default:
		return ErrInvalidResolution
	}
	e.log.Info("conflict resolved", "item", item.Name, "file", relPath, "resolution", resolution)
	return e.store.UpsertItem(ctx, item)
}

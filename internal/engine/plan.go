package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/daknoblo/AutoFileMover/internal/ai"
	"github.com/daknoblo/AutoFileMover/internal/mediainfo"
	"github.com/daknoblo/AutoFileMover/internal/mover"
	"github.com/daknoblo/AutoFileMover/internal/scanner"
	"github.com/daknoblo/AutoFileMover/internal/store"
)

// ApplyFileAction performs a single planned action (move or delete) for one file
// inside an item. It is blocked while What-If is enabled.
func (e *Engine) ApplyFileAction(ctx context.Context, id int64, relPath, action string) error {
	item, release, err := e.lockItemByID(ctx, id)
	if err != nil {
		return err
	}
	defer release()

	if settings, err := e.store.LoadAppSettings(ctx); err == nil && settings.DryRun {
		return ErrDryRun
	}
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
	if action == store.FileActionMove {
		if err := ensureTargetDirsExist(item.Files[idx : idx+1]); err != nil {
			return err
		}
	}
	e.startPhase(PhaseMoving, 1)
	defer e.finishProgress()
	e.updateProgress(0, filepath.Base(relPath))
	if err := e.execFile(ctx, item, &item.Files[idx], action); err != nil {
		// Persist regardless so a partially applied change is never lost.
		item.Status = store.StatusError
		item.ErrorMessage = err.Error()
		if uerr := e.store.UpsertItem(ctx, item); uerr != nil {
			e.log.Error("persist file action error", "id", id, "err", uerr)
		}
		return err
	}
	e.finalize(ctx, item)
	if !pendingWork(item.Files) {
		item.Status = store.StatusConfirmed
		item.ErrorMessage = ""
	}
	return e.store.UpsertItem(ctx, item)
}

// PlanFileAction sets the planned action for a single file WITHOUT touching the
// filesystem. The review UI uses it for the per-file toggle buttons; execution
// happens later via ApplyPlan ("Apply"). Detecting whether the new destination
// collides with an existing file needs a directory listing, so it is left to the
// queued JobDetectConflicts scan — the toggle itself must persist instantly even
// while the storage is saturated.
func (e *Engine) PlanFileAction(ctx context.Context, id int64, relPath, action string) error {
	switch action {
	case store.FileActionMove, store.FileActionDelete, store.FileActionKeep:
	default:
		return ErrInvalidAction
	}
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
	if f.Done {
		return ErrFileDone
	}
	f.Action = action
	f.Overwrite = false
	f.OverwritePath = ""
	f.Conflict = nil
	if action == store.FileActionMove && relPath != "" && item.TargetPath != "" {
		f.TargetPath = filepath.Join(item.TargetPath, filepath.Base(relPath))
	} else {
		f.TargetPath = ""
	}
	// Manually planning an action means the user is taking over a failed or
	// unresolved classification: clear the error state and route it as review.
	if item.Status == store.StatusError {
		item.Status = store.StatusPendingReview
		item.ErrorMessage = ""
	}
	return e.store.UpsertItem(ctx, item)
}

// executePlan runs every undecided move/delete file then cleans up. When
// reportProgress is true it updates the shared Progress per file so the UI can
// show the running file operation; the scan path passes false (its own progress
// already covers it). Every completed file is persisted immediately so an
// interrupted multi-file plan resumes exactly where it stopped.
func (e *Engine) executePlan(ctx context.Context, item *store.Item, reportProgress bool) error {
	done := 0
	for i := range item.Files {
		f := &item.Files[i]
		if f.Done || (f.Action != store.FileActionMove && f.Action != store.FileActionDelete) {
			continue
		}
		if reportProgress {
			e.updateProgress(done, filepath.Base(f.RelPath))
		}
		if err := e.execFile(ctx, item, f, f.Action); err != nil {
			if uerr := e.store.UpsertItem(ctx, item); uerr != nil {
				e.log.Error("persist partial plan", "item", item.Name, "err", uerr)
			}
			return err
		}
		done++
		if uerr := e.store.UpsertItem(ctx, item); uerr != nil {
			e.log.Error("persist plan progress", "item", item.Name, "err", uerr)
		}
	}
	if reportProgress {
		e.updateProgress(done, "")
	}
	e.finalize(ctx, item)
	return nil
}

// ensureTargetDirsExist verifies that every planned destination folder is still
// there. Picking a target no longer stats it — that syscall cannot be cancelled
// and belongs nowhere near an HTTP handler — so the check happens here, in the
// worker. Without it a folder that was renamed on the share since the dropdown
// was rendered would be silently recreated by the MkdirAll inside mover.Move,
// filing the media into a directory the user never chose.
func ensureTargetDirsExist(files []store.File) error {
	checked := make(map[string]bool)
	for i := range files {
		f := &files[i]
		if f.Done || f.Action != store.FileActionMove || f.TargetPath == "" {
			continue
		}
		dir := filepath.Dir(f.TargetPath)
		if checked[dir] {
			continue
		}
		checked[dir] = true
		info, err := os.Stat(dir)
		if err != nil {
			if os.IsNotExist(err) {
				return fmt.Errorf("%w: %s", ErrTargetDirMissing, dir)
			}
			// Anything else (share down, timeout) is transient: let the queue retry.
			return fmt.Errorf("Zielordner prüfen: %w", err)
		}
		if !info.IsDir() {
			return fmt.Errorf("%w: %s", ErrTargetDirMissing, dir)
		}
	}
	return nil
}

// countPending counts files still waiting for a move/delete.
func countPending(files []store.File) int {
	n := 0
	for _, f := range files {
		if !f.Done && (f.Action == store.FileActionMove || f.Action == store.FileActionDelete) {
			n++
		}
	}
	return n
}

// placedByPlan reports whether path holds a file this plan has moved there.
func placedByPlan(item *store.Item, current *store.File, path string) bool {
	for i := range item.Files {
		f := &item.Files[i]
		if f != current && f.Done && f.Action == store.FileActionMove && strings.EqualFold(f.TargetPath, path) {
			return true
		}
	}
	return false
}

// execFile moves or deletes a single file and marks it done.
func (e *Engine) execFile(ctx context.Context, item *store.Item, f *store.File, action string) error {
	src := filepath.Join(item.SourcePath, f.RelPath)
	if item.IsSingleFile() {
		// A folder holding one file of its own name is not a loose file: acting on
		// the folder would take along whatever arrived in it since.
		info, err := os.Lstat(item.SourcePath)
		if errors.Is(err, fs.ErrNotExist) || (err == nil && !info.IsDir()) {
			src = item.SourcePath
		}
	}
	switch action {
	case store.FileActionMove:
		dest := f.TargetPath
		if dest == "" && item.TargetPath != "" {
			dest = filepath.Join(item.TargetPath, filepath.Base(f.RelPath))
		}
		if dest == "" {
			return fmt.Errorf("%w: %s", ErrNoTarget, f.RelPath)
		}
		dropStaleOverwrite(f)
		// old is the existing file the user chose to replace. It may differ from
		// dest for a same-episode collision.
		old := ""
		if f.Overwrite {
			old = f.OverwritePath
			if old == "" {
				old = dest
			}
		}
		if old != "" && placedByPlan(item, f, old) {
			if old == dest {
				return fmt.Errorf("%s was just filled by this plan: %w", dest, fs.ErrExist)
			}
			old = ""
		}
		switch {
		case old != "":
			if err := mover.Replace(ctx, src, dest, old, f.Size); err != nil {
				return fmt.Errorf("vorhandene Datei ersetzen: %w", err)
			}
			e.log.Info("replaced existing target", "replaced", old, "dest", dest)
		case mover.Arrived(src, dest, f.Size):
			e.log.Info("file already moved by an earlier run", "file", f.RelPath, "dest", dest)
		default:
			if _, err := mover.Move(ctx, src, filepath.Dir(dest)); err != nil {
				return err
			}
		}
		f.TargetPath = dest
		f.Overwrite = false
		f.OverwritePath = ""
		f.Conflict = nil
		e.log.Info("moved file", "file", f.RelPath, "dest", dest)
	case store.FileActionDelete:
		del := mover.Delete
		if f.RelPath == "" {
			del = removeEmptyFolder
		}
		if err := del(ctx, src); err != nil {
			return err
		}
		e.log.Info("deleted file", "file", src)
	default:
		return fmt.Errorf("%w: %s", ErrInvalidAction, f.RelPath)
	}
	f.Action = action
	f.Done = true
	return nil
}

// removeEmptyFolder carries out the "empty folder" plan. Files may have arrived
// since it was made, so the folder is read again and only empty directories are
// ever removed, never a tree with content.
func removeEmptyFolder(ctx context.Context, path string) error {
	c, err := scanner.Inspect(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(c.Files) > 0 || c.SkippedFiles > 0 {
		return fmt.Errorf("%w: %s", ErrFolderNotEmpty, path)
	}
	if err := mover.RemoveEmptyDirs(ctx, path); err != nil {
		return err
	}
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: %s", ErrFolderNotEmpty, path)
	}
	return nil
}

// finalize prunes the source folder once nothing is left to process: any
// directories that became empty (e.g. the per-episode sub-folders of a season
// pack whose videos were moved out) are removed, and the source folder itself
// if it ends up empty.
func (e *Engine) finalize(ctx context.Context, item *store.Item) {
	if pendingWork(item.Files) {
		return // work remaining
	}
	if !item.IsSingleFile() {
		if err := mover.RemoveEmptyDirs(ctx, item.SourcePath); err != nil {
			e.log.Warn("cleanup source folder", "path", item.SourcePath, "err", err)
		}
	}
}

// pendingWork reports whether any move/delete file is still waiting to run.
func pendingWork(files []store.File) bool {
	for i := range files {
		f := files[i]
		if !f.Done && (f.Action == store.FileActionMove || f.Action == store.FileActionDelete) {
			return true
		}
	}
	return false
}

// applyDecisions maps the AI per-file decisions onto the item files and resolves
// a destination path for every file that should move into destDir. Matching is
// tolerant: it first tries the exact relative path, then falls back to the base
// file name, so a model that returns a slightly different path still maps.
func applyDecisions(files []store.File, decisions []ai.FileDecision, destDir string) {
	byPath := make(map[string]ai.FileDecision, len(decisions))
	byBase := make(map[string]ai.FileDecision, len(decisions))
	for _, d := range decisions {
		p := strings.TrimSpace(d.Path)
		byPath[p] = d
		base := filepath.Base(filepath.FromSlash(p))
		if _, exists := byBase[base]; !exists {
			byBase[base] = d
		}
	}
	sharedBase := make(map[string]int, len(files))
	for i := range files {
		sharedBase[filepath.Base(files[i].RelPath)]++
	}
	for i := range files {
		if files[i].Done {
			continue
		}
		// A fresh classification re-evaluates collisions from scratch.
		files[i].Overwrite = false
		files[i].OverwritePath = ""
		files[i].Conflict = nil
		d, ok := byPath[files[i].RelPath]
		if !ok {
			base := filepath.Base(files[i].RelPath)
			d, ok = byBase[base]
			// A decision matched by name alone may belong to a namesake.
			if d.Action == ai.ActionDelete && sharedBase[base] > 1 {
				ok = false
			}
		}
		if !ok {
			files[i].Action = store.FileActionKeep
			continue
		}
		files[i].Action = d.Action
		files[i].Probability = d.Confidence
		files[i].Reason = d.Reason
		if d.Action == store.FileActionMove && destDir != "" {
			files[i].TargetPath = filepath.Join(destDir, filepath.Base(files[i].RelPath))
		}
	}
	protectVideos(files)
}

// maxSampleSize bounds what can pass as a sample or trailer. Anything larger is
// reviewed, whatever it is called.
const maxSampleSize = 1 << 30

var (
	// reExtraName matches a marker at the end of a name, or "sample-" in front.
	// The same words elsewhere are part of a title ("Trailer Park Boys").
	reExtraName = regexp.MustCompile(`(?i)(?:^|[\s._\-\[(])(?:sample|trailer|teaser)\d?[\])]?$|^sample-`)
	// rePartName matches episode and part numbers that mediainfo does not read.
	rePartName = regexp.MustCompile(`(?i)(?:^|[^a-z])(?:e|ep|episode|folge|part|pt|cd|dvd|disc|disk|teil)[\s._-]*\d{1,3}(?:[^a-z0-9]|$)|\s-\s\d{1,4}(?:\D|$)`)
)

var extraFolders = map[string]bool{"sample": true, "samples": true, "trailer": true, "trailers": true}

// protectedVideoExts are all formats holding footage, a superset of videoExts.
var protectedVideoExts = map[string]bool{
	".m2ts": true, ".mts": true, ".m2v": true, ".webm": true, ".flv": true, ".vob": true,
	".iso": true, ".img": true, ".ogv": true, ".ogm": true, ".divx": true, ".3gp": true,
}

func isFootage(relPath string) bool {
	return isVideo(relPath) || protectedVideoExts[strings.ToLower(filepath.Ext(relPath))]
}

// hasExtraMarker reports whether the name or folder marks a video as a sample or
// trailer.
func hasExtraMarker(relPath string) bool {
	parts := strings.Split(filepath.ToSlash(relPath), "/")
	for _, dir := range parts[:len(parts)-1] {
		if extraFolders[strings.ToLower(dir)] {
			return true
		}
	}
	name := parts[len(parts)-1]
	return reExtraName.MatchString(strings.TrimSuffix(name, filepath.Ext(name)))
}

// protectVideos turns every AI delete of a video into a manual review unless the
// video clearly is a sample or trailer. Episodes, movie parts and the feature
// can look like junk to a model, and a deletion cannot be undone. Next to other
// videos a sample must also be far smaller than the largest of them (for an
// episode: than that same episode); on its own it must not be numbered like an
// episode or part.
//
// Only AI decisions pass through here; an explicit per-file choice by the user
// takes a different path and is never overridden.
func protectVideos(files []store.File) {
	for i := range files {
		f := &files[i]
		if f.Done || f.Action != store.FileActionDelete || !isFootage(f.RelPath) {
			continue
		}
		if !clearlyExtra(files, f) {
			f.Action = store.FileActionKeep
			f.TargetPath = ""
			f.Reason = "not clearly a sample or trailer; needs review before deletion"
		}
	}
}

func clearlyExtra(files []store.File, f *store.File) bool {
	if !hasExtraMarker(f.RelPath) || f.Size >= maxSampleSize {
		return false
	}
	name := filepath.Base(f.RelPath)
	episode := mediainfo.Episode(name)
	// Completed files count: once the feature has been moved, its sample must
	// stay deletable.
	found, largest := false, int64(0)
	for _, o := range files {
		if isFootage(o.RelPath) && !hasExtraMarker(o.RelPath) &&
			(episode == "" || mediainfo.Episode(filepath.Base(o.RelPath)) == episode) {
			found = true
			largest = max(largest, o.Size)
		}
	}
	if found {
		return f.Size <= largest/4
	}
	return episode == "" && !rePartName.MatchString(name)
}

// anyUndecidedVideo reports whether a video still waits for a decision, which
// sends the whole item to review instead of processing it automatically.
func anyUndecidedVideo(files []store.File) bool {
	for _, f := range files {
		if !f.Done && f.Action == store.FileActionKeep && isFootage(f.RelPath) {
			return true
		}
	}
	return false
}

// applyAndDetect maps the AI per-file decisions onto the item files and then
// re-checks each planned move for a collision with an existing target file.
// The two steps always run together after a (re)classification.
func (e *Engine) applyAndDetect(files []store.File, decisions []ai.FileDecision, destDir string) {
	applyDecisions(files, decisions, destDir)
	e.detectConflicts(files)
}

// hasMovable reports whether at least one file is planned to move with a target.
func hasMovable(files []store.File) bool {
	for _, f := range files {
		if f.Action == store.FileActionMove && f.TargetPath != "" {
			return true
		}
	}
	return false
}

// anyUnresolvedMove reports whether a file should move but has no target yet.
func anyUnresolvedMove(files []store.File) bool {
	for _, f := range files {
		if !f.Done && f.Action == store.FileActionMove && f.TargetPath == "" {
			return true
		}
	}
	return false
}

// anyUnresolvedConflict reports whether a file planned to move still collides
// with an existing target file that the user has not resolved yet.
func anyUnresolvedConflict(files []store.File) bool {
	for i := range files {
		if !files[i].Done && files[i].Action == store.FileActionMove && files[i].Conflict != nil {
			return true
		}
	}
	return false
}

// routeFilesToTarget points every movable file at destDir. Choosing a target by
// hand is itself the decision to move, so undecided files (no action yet) and
// files still parked in "keep" (review) are switched to "move". Only an explicit
// "delete" and already-done files are left untouched. Any collision recorded for
// the previous destination is dropped: it says nothing about the new one, and
// re-scanning is the queued conflict job's task.
func routeFilesToTarget(files []store.File, destDir string) {
	for i := range files {
		f := &files[i]
		if f.Done || f.RelPath == "" {
			continue
		}
		if f.Action == store.FileActionDelete {
			continue
		}
		f.Action = store.FileActionMove
		f.TargetPath = filepath.Join(destDir, filepath.Base(f.RelPath))
		f.Overwrite = false
		f.OverwritePath = ""
		f.Conflict = nil
	}
}

package mover

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Tests substitute these to simulate another filesystem and interruptions.
var (
	rename     = os.Rename
	remove     = os.Remove
	copyStaged = copyFile
)

// Arrived reports whether an earlier, interrupted run already moved src to
// dest: the source is gone and dest holds a file of the expected size.
func Arrived(src, dest string, size int64) bool {
	if _, err := os.Lstat(src); !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	info, err := os.Lstat(dest)
	return err == nil && info.Mode().IsRegular() && info.Size() == size
}

// Replace moves the file src to dest, superseding the file old, which may be
// dest itself or another release next to it. Nothing is removed before the new
// file is completely in place, so every interruption or error leaves at least
// one complete version behind. Running it again finishes the job.
//
// size is the expected size of src; 0 skips that check.
func Replace(ctx context.Context, src, dest, old string, size int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := os.Lstat(src)
	if err != nil {
		if Arrived(src, dest, size) {
			return removeSuperseded(old, dest)
		}
		return fmt.Errorf("source: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("source is not a regular file: %s: %w", src, fs.ErrExist)
	}
	if size > 0 && info.Size() != size {
		return fmt.Errorf("source changed since it was reviewed: %s: %w", src, fs.ErrExist)
	}

	existing, err := os.Lstat(dest)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		// An unreadable destination must not be taken for a free one.
		return fmt.Errorf("destination: %w", err)
	}
	if err == nil {
		if os.SameFile(info, existing) {
			return fmt.Errorf("source and destination are the same file: %s: %w", dest, fs.ErrExist)
		}
		isOld, err := sameEntry(dest, old)
		if err != nil {
			return err
		}
		if !isOld {
			// A copy across filesystems may have been interrupted after the new
			// file arrived. The source is kept: it costs space, never data.
			delivered, err := sameContent(ctx, src, dest)
			if err != nil {
				return err
			}
			if !delivered {
				return fmt.Errorf("destination already exists: %s: %w", dest, fs.ErrExist)
			}
			return removeSuperseded(old, dest)
		}
	}

	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return fmt.Errorf("create destination: %w", err)
	}
	// Same filesystem: the rename is atomic and supersedes dest in one step.
	if err := rename(src, dest); err == nil {
		syncDir(filepath.Dir(dest))
		return removeSuperseded(old, dest)
	}

	tmp := stagingPath(dest)
	if err := remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove stale partial copy: %w", err)
	}
	if err := stage(ctx, src, tmp, info); err != nil {
		_ = remove(tmp)
		return fmt.Errorf("copy: %w", err)
	}
	if err := rename(tmp, dest); err != nil {
		_ = remove(tmp)
		return fmt.Errorf("put new file in place: %w", err)
	}
	syncDir(filepath.Dir(dest))
	if err := removeSuperseded(old, dest); err != nil {
		return err
	}
	if err := remove(src); err != nil {
		return fmt.Errorf("copied but failed to remove source: %w", err)
	}
	return nil
}

// stage copies src completely to tmp.
func stage(ctx context.Context, src, tmp string, info os.FileInfo) error {
	if err := copyStaged(ctx, src, tmp, info); err != nil {
		return err
	}
	copied, err := os.Lstat(tmp)
	if err != nil {
		return err
	}
	if copied.Size() != info.Size() {
		return fmt.Errorf("incomplete copy: %d of %d bytes", copied.Size(), info.Size())
	}
	return nil
}

// stagingPath is a short, hidden name next to dest. It is derived from dest so a
// retry finds and discards what an interrupted run left behind.
func stagingPath(dest string) string {
	sum := sha256.Sum256([]byte(filepath.Base(dest)))
	return filepath.Join(filepath.Dir(dest), fmt.Sprintf(".afm-part-%x", sum[:8]))
}

// removeSuperseded deletes old unless it is the file that now sits at dest.
func removeSuperseded(old, dest string) error {
	same, err := sameEntry(old, dest)
	if err != nil || same {
		return err
	}
	info, err := os.Lstat(old)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect replaced file: %w", err)
	}
	if info.IsDir() {
		return fmt.Errorf("refusing to replace a directory: %s: %w", old, fs.ErrExist)
	}
	if err := remove(old); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove replaced file: %w", err)
	}
	return nil
}

// sameEntry reports whether two paths name the same directory entry. Names that
// differ only in case are one file on a case-insensitive share, where deleting
// one would delete the other; they count as two only if both are listed.
func sameEntry(a, b string) (bool, error) {
	if a == b {
		return true, nil
	}
	ai, aerr := os.Lstat(a)
	bi, berr := os.Lstat(b)
	if aerr != nil || berr != nil {
		for _, err := range []error{aerr, berr} {
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return false, err
			}
		}
		return false, nil
	}
	if os.SameFile(ai, bi) {
		return true, nil
	}
	if filepath.Dir(a) != filepath.Dir(b) || !strings.EqualFold(filepath.Base(a), filepath.Base(b)) {
		return false, nil
	}
	entries, err := os.ReadDir(filepath.Dir(a))
	if err != nil {
		return false, err
	}
	found := 0
	for _, e := range entries {
		if e.Name() == filepath.Base(a) || e.Name() == filepath.Base(b) {
			found++
		}
	}
	return found < 2, nil
}

func sameContent(ctx context.Context, a, b string) (bool, error) {
	ai, err := os.Lstat(a)
	if err != nil {
		return false, err
	}
	bi, err := os.Lstat(b)
	if err != nil {
		return false, err
	}
	if !bi.Mode().IsRegular() || ai.Size() != bi.Size() {
		return false, nil
	}
	af, err := os.Open(a)
	if err != nil {
		return false, err
	}
	defer func() { _ = af.Close() }()
	bf, err := os.Open(b)
	if err != nil {
		return false, err
	}
	defer func() { _ = bf.Close() }()

	abuf, bbuf := make([]byte, copyChunk), make([]byte, copyChunk)
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		n, aerr := io.ReadFull(af, abuf)
		m, berr := io.ReadFull(bf, bbuf)
		if !bytes.Equal(abuf[:n], bbuf[:m]) {
			return false, nil
		}
		for _, err := range []error{aerr, berr} {
			if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
				return false, err
			}
		}
		if aerr != nil || berr != nil {
			return true, nil
		}
	}
}

// syncDir makes a rename durable before anything else is removed. Network shares
// may not support it, so it is best effort.
func syncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

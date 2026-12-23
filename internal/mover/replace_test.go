package mover

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

type interrupted struct{}

// hook makes every filesystem step countable. Step crashAt dies before it runs;
// a copy counts twice, so it can also die with half of the file written.
func hook(t *testing.T, src string, crossDevice bool, crashAt int) {
	t.Helper()
	steps := 0
	tick := func() {
		steps++
		if steps == crashAt {
			panic(interrupted{})
		}
	}
	rename = func(a, b string) error {
		tick()
		if crossDevice && a == src {
			return syscall.EXDEV
		}
		return os.Rename(a, b)
	}
	remove = func(p string) error { tick(); return os.Remove(p) }
	copyStaged = func(ctx context.Context, from, to string, info os.FileInfo) error {
		tick()
		if err := os.WriteFile(to, []byte("new"), 0o644); err != nil {
			return err
		}
		tick()
		if err := os.Remove(to); err != nil {
			return err
		}
		return copyFile(ctx, from, to, info)
	}
	t.Cleanup(unhook)
}

func unhook() { rename, remove, copyStaged = os.Rename, os.Remove, copyFile }

func put(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func holds(path, content string) bool {
	got, err := os.ReadFile(path)
	return err == nil && string(got) == content
}

func TestReplaceSurvivesAnInterruptionAtEveryStep(t *testing.T) {
	const oldData, newData = "old release", "the new release"
	for _, crossDevice := range []bool{false, true} {
		for _, oldName := range []string{"new.mkv", "old.mkv"} {
			t.Run(fmt.Sprintf("crossDevice=%v/old=%s", crossDevice, oldName), func(t *testing.T) {
				for step := 1; ; step++ {
					dir := t.TempDir()
					src := filepath.Join(dir, "src", "new.mkv")
					dest := filepath.Join(dir, "lib", "new.mkv")
					old := filepath.Join(dir, "lib", oldName)
					put(t, src, newData)
					put(t, old, oldData)

					hook(t, src, crossDevice, step)
					crashed := func() (crashed bool) {
						defer func() {
							if r := recover(); r != nil {
								if _, ok := r.(interrupted); !ok {
									panic(r)
								}
								crashed = true
							}
						}()
						if err := Replace(t.Context(), src, dest, old, int64(len(newData))); err != nil {
							t.Fatalf("step %d: %v", step, err)
						}
						return false
					}()
					unhook()

					if !holds(src, newData) && !holds(dest, newData) {
						t.Fatalf("step %d: the new file is lost", step)
					}
					if !holds(old, oldData) && !holds(dest, newData) {
						t.Fatalf("step %d: neither version is complete", step)
					}
					hook(t, src, crossDevice, 0)
					if err := Replace(t.Context(), src, dest, old, int64(len(newData))); err != nil {
						t.Fatalf("step %d: retry: %v", step, err)
					}
					unhook()
					if !holds(dest, newData) {
						t.Fatalf("step %d: retry did not finish", step)
					}
					if _, err := os.Stat(old); old != dest && !os.IsNotExist(err) {
						t.Fatalf("step %d: superseded file left behind", step)
					}
					if _, err := os.Stat(stagingPath(dest)); !os.IsNotExist(err) {
						t.Fatalf("step %d: partial copy left behind", step)
					}
					if !crashed {
						break
					}
				}
			})
		}
	}
}

func TestReplaceKeepsTheOldFileWhenTheCopyFails(t *testing.T) {
	dir := t.TempDir()
	src, dest := filepath.Join(dir, "src", "a.mkv"), filepath.Join(dir, "lib", "a.mkv")
	put(t, src, "new")
	put(t, dest, "old")
	hook(t, src, true, 0)
	copyStaged = func(_ context.Context, _, to string, _ os.FileInfo) error {
		put(t, to, "n")
		return errors.New("share went away")
	}
	if err := Replace(t.Context(), src, dest, dest, 3); err == nil {
		t.Fatal("expected an error")
	}
	if !holds(src, "new") || !holds(dest, "old") {
		t.Fatal("a failed copy must leave both versions untouched")
	}
	if _, err := os.Stat(stagingPath(dest)); !os.IsNotExist(err) {
		t.Error("partial copy left behind")
	}
}

func TestReplaceRefusesAChangedSource(t *testing.T) {
	dir := t.TempDir()
	src, dest := filepath.Join(dir, "src.mkv"), filepath.Join(dir, "dest.mkv")
	put(t, src, "trunc")
	put(t, dest, "old")
	if err := Replace(t.Context(), src, dest, dest, 100); err == nil {
		t.Fatal("expected an error")
	}
	if !holds(dest, "old") {
		t.Fatal("old file must survive")
	}
}

// On a case-insensitive filesystem both spellings are one file; on a
// case-sensitive one they are two. The new file must survive either way.
func TestReplaceWithANameDifferingOnlyInCase(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src", "movie.mkv")
	old, dest := filepath.Join(dir, "lib", "Movie.mkv"), filepath.Join(dir, "lib", "movie.mkv")
	put(t, src, "new")
	put(t, old, "old")
	if err := Replace(t.Context(), src, dest, old, 3); err != nil {
		t.Fatal(err)
	}
	if !holds(dest, "new") {
		t.Fatal("the new file is lost")
	}
}

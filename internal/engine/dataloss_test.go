package engine

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/daknoblo/AutoFileMover/internal/ai"
	"github.com/daknoblo/AutoFileMover/internal/scanner"
	"github.com/daknoblo/AutoFileMover/internal/store"
)

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func wantContent(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Errorf("file lost: %v", err)
		return
	}
	if string(got) != want {
		t.Errorf("%s = %q, want %q", filepath.Base(path), got, want)
	}
}

func moveFile(relPath, dest, content string) store.File {
	return store.File{RelPath: relPath, Size: int64(len(content)), Action: store.FileActionMove, TargetPath: dest}
}

func saveItem(t *testing.T, st *store.Store, source string, files ...store.File) *store.Item {
	t.Helper()
	item := &store.Item{SourcePath: source, Name: filepath.Base(source), Status: store.StatusPendingReview, Files: files}
	if err := st.UpsertItem(t.Context(), item); err != nil {
		t.Fatal(err)
	}
	return item
}

func TestSubtitlesNeverCollideWithVideos(t *testing.T) {
	entries := []destEntry{{name: "Show.S01E01.720p.mkv"}, {name: "Show.S01E01.de.srt"}}
	for _, in := range []string{"Show.S01E01.srt", "Show.S01E01.en.srt", "Show.S01E01.nfo"} {
		if m := findConflict(in, entries); m != nil {
			t.Errorf("%s collides with %s", in, m.name)
		}
	}
	if m := findConflict("show.s01e01.DE.srt", entries); m == nil || m.name != "Show.S01E01.de.srt" {
		t.Errorf("equally named subtitles must still collide, got %+v", m)
	}
}

// A decision saved by an older version can point a subtitle at a video.
func TestStoredSubtitleReplaceNeverDeletesAVideo(t *testing.T) {
	for _, tc := range []struct {
		name         string
		replaceVideo bool
	}{{"video replaced under the same name", true}, {"existing video kept", false}} {
		t.Run(tc.name, func(t *testing.T) {
			eng, st, dir := testEngine(t)
			src, lib := filepath.Join(dir, "src", "Show.S01E01"), filepath.Join(dir, "lib")
			video, sub := "Show.S01E01.mkv", "Show.S01E01.srt"
			writeTestFile(t, filepath.Join(lib, video), "old video")
			writeTestFile(t, filepath.Join(src, video), "new video")
			writeTestFile(t, filepath.Join(src, sub), "new sub")

			v := moveFile(video, filepath.Join(lib, video), "new video")
			v.Overwrite, v.OverwritePath = true, v.TargetPath
			want := "new video"
			if !tc.replaceVideo {
				v = store.File{RelPath: video, Size: 9, Action: store.FileActionDelete}
				want = "old video"
			}
			s := moveFile(sub, filepath.Join(lib, sub), "new sub")
			s.Overwrite, s.OverwritePath = true, filepath.Join(lib, video)
			item := saveItem(t, st, src, v, s)

			if err := eng.ApplyPlan(t.Context(), item.ID); err != nil {
				t.Fatalf("apply: %v", err)
			}
			wantContent(t, filepath.Join(lib, video), want)
			wantContent(t, filepath.Join(lib, sub), "new sub")
		})
	}
}

// An unresolved collision saved by an older version must not offer a deletion.
func TestStoredSubtitleVideoConflictDeletesNothing(t *testing.T) {
	for _, resolution := range []string{"replace", "keep"} {
		eng, st, dir := testEngine(t)
		sub := moveFile("Show.S01E01.srt", filepath.Join(dir, "lib", "Show.S01E01.srt"), "sub")
		sub.Conflict = &store.FileConflict{ExistingPath: filepath.Join(dir, "lib", "Show.S01E01.mkv")}
		item := saveItem(t, st, filepath.Join(dir, "src", "Show"), sub)
		if err := eng.ResolveConflict(t.Context(), item.ID, sub.RelPath, resolution); err != nil {
			t.Fatal(err)
		}
		got, err := st.GetItem(t.Context(), item.ID)
		if err != nil {
			t.Fatal(err)
		}
		if f := got.Files[0]; f.Action != store.FileActionMove || f.Overwrite || f.Conflict != nil {
			t.Errorf("%s: %+v", resolution, f)
		}
	}
}

func TestFailedReplaceKeepsTheOldFile(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, src, dest string)
	}{
		{"source missing", func(*testing.T, string, string) {}},
		{"destination taken by another file", func(t *testing.T, src, dest string) {
			writeTestFile(t, src, "new")
			writeTestFile(t, dest, "someone else")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng, st, dir := testEngine(t)
			src, lib := filepath.Join(dir, "src", "Show"), filepath.Join(dir, "lib")
			name := "Show.S01E01.1080p.mkv"
			old := filepath.Join(lib, "Show.S01E01.720p.mkv")
			writeTestFile(t, old, "old")
			tc.setup(t, filepath.Join(src, name), filepath.Join(lib, name))

			f := moveFile(name, filepath.Join(lib, name), "new")
			f.Overwrite, f.OverwritePath = true, old
			item := saveItem(t, st, src, f)

			if err := eng.execFile(t.Context(), item, &item.Files[0], store.FileActionMove); err == nil {
				t.Error("expected the replacement to fail")
			}
			wantContent(t, old, "old")
		})
	}
}

// The process died after the move but before the step was recorded.
func TestRetryOfAFinishedReplaceKeepsTheNewFile(t *testing.T) {
	for _, oldName := range []string{"Show.S01E01.1080p.mkv", "Show.S01E01.720p.mkv"} {
		t.Run(oldName, func(t *testing.T) {
			eng, st, dir := testEngine(t)
			src, lib := filepath.Join(dir, "src", "Show"), filepath.Join(dir, "lib")
			name := "Show.S01E01.1080p.mkv"
			dest, old := filepath.Join(lib, name), filepath.Join(lib, oldName)
			if old != dest {
				writeTestFile(t, old, "old")
			}
			writeTestFile(t, dest, "new video")
			writeTestFile(t, filepath.Join(src, "left.nfo"), "x")

			f := moveFile(name, dest, "new video")
			f.Overwrite, f.OverwritePath = true, old
			item := saveItem(t, st, src, f)

			if err := eng.ApplyPlan(t.Context(), item.ID); err != nil {
				t.Fatalf("retry: %v", err)
			}
			wantContent(t, dest, "new video")
			if _, err := os.Stat(old); old != dest && !os.IsNotExist(err) {
				t.Error("the superseded file should be gone")
			}
		})
	}
}

// A folder named like its only file must not be treated as that file.
func TestDeleteInWrapperFolderKeepsLateFiles(t *testing.T) {
	eng, st, dir := testEngine(t)
	src := filepath.Join(dir, "src", "Clip.mkv")
	writeTestFile(t, filepath.Join(src, "Clip.mkv"), "clip")
	writeTestFile(t, filepath.Join(src, "late.mkv"), "late")
	item := saveItem(t, st, src, store.File{RelPath: "Clip.mkv", Action: store.FileActionDelete})
	if err := eng.ApplyPlan(t.Context(), item.ID); err != nil {
		t.Fatal(err)
	}
	wantContent(t, filepath.Join(src, "late.mkv"), "late")
}

// aiServer answers every chat completion with the given classification.
func aiServer(t *testing.T, res ai.Result) string {
	t.Helper()
	content, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": string(content)}}},
		})
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestAutoMoveOnlyDeletesCertainFiles(t *testing.T) {
	for _, tc := range []struct {
		name       string
		second     string
		confidence float64
		wantStatus string
	}{
		{"certain junk", "movie.nfo", 0.99, store.StatusAutoMoved},
		{"uncertain file", "movie.nfo", 0.5, store.StatusPendingReview},
		{"video without sample marker", "bonus.mkv", 0.99, store.StatusPendingReview},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng, st, dir := testEngine(t)
			src, lib := filepath.Join(dir, "src", "Movie"), filepath.Join(dir, "lib")
			writeTestFile(t, filepath.Join(src, "movie.mkv"), "the whole feature")
			writeTestFile(t, filepath.Join(src, tc.second), "x")
			if err := os.MkdirAll(lib, 0o755); err != nil {
				t.Fatal(err)
			}
			if _, err := st.AddLibrary(t.Context(), "Movies", store.KindMovie, lib); err != nil {
				t.Fatal(err)
			}
			url := aiServer(t, ai.Result{Type: "movie", Library: "Movies", Confidence: 0.99, Files: []ai.FileDecision{
				{Path: "movie.mkv", Action: ai.ActionMove, Confidence: 0.99},
				{Path: tc.second, Action: ai.ActionDelete, Confidence: tc.confidence},
			}})
			if err := st.SaveAppSettings(t.Context(), store.AppSettings{
				AIBaseURL: url, AIModel: "gpt", AIAPIKey: "k", Threshold: 0.9, AutoMove: true,
			}); err != nil {
				t.Fatal(err)
			}
			sc, err := eng.newScanContext(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			cand, err := scanner.Inspect(src)
			if err != nil {
				t.Fatal(err)
			}
			if err := eng.processCandidate(t.Context(), sc, cand, filepath.Dir(src)); err != nil {
				t.Fatal(err)
			}
			item, err := st.FindItemBySource(t.Context(), src)
			if err != nil || item == nil {
				t.Fatalf("item: %v", err)
			}
			if item.Status != tc.wantStatus {
				t.Errorf("status = %s, want %s", item.Status, tc.wantStatus)
			}
			if tc.wantStatus == store.StatusPendingReview {
				wantContent(t, filepath.Join(src, tc.second), "x")
			}
		})
	}
}

func TestOnlyClearSamplesAreDeletedAutomatically(t *testing.T) {
	const mb = 1 << 20
	for _, tc := range []struct {
		name  string
		main  store.File
		extra store.File
		want  string
	}{
		{"episode", store.File{RelPath: "Show.S01E01.mkv", Size: 2000 * mb}, store.File{RelPath: "Show.S01E02.mkv", Size: 300 * mb}, store.FileActionKeep},
		{"episode, other notation", store.File{RelPath: "Show - 01.mkv", Size: 2000 * mb}, store.File{RelPath: "Show - 02.mkv", Size: 300 * mb}, store.FileActionKeep},
		{"movie part", store.File{RelPath: "Movie.CD1.avi", Size: 900 * mb}, store.File{RelPath: "Movie.CD2.avi", Size: 200 * mb}, store.FileActionKeep},
		{"title contains marker word", store.File{RelPath: "Trailer.Park.Show.S01E01.mkv", Size: 2000 * mb}, store.File{RelPath: "Trailer.Park.Show.S01E02.mkv", Size: 300 * mb}, store.FileActionKeep},
		{"episode titled like a marker", store.File{RelPath: "Show.S01E01.mkv", Size: 2000 * mb}, store.File{RelPath: "Show.S01E02.The.Sample.mkv", Size: 300 * mb}, store.FileActionKeep},
		{"unnamed extra", store.File{RelPath: "movie.mkv", Size: 5000 * mb}, store.File{RelPath: "second.m2ts", Size: 45 * mb}, store.FileActionKeep},
		{"sample suffix", store.File{RelPath: "Show.S01E01.mkv", Size: 2000 * mb}, store.File{RelPath: "Show.S01E01-sample.mkv", Size: 45 * mb}, store.FileActionDelete},
		{"sample prefix", store.File{RelPath: "movie.mkv", Size: 5000 * mb}, store.File{RelPath: "sample-movie.mkv", Size: 45 * mb}, store.FileActionDelete},
		{"sample folder", store.File{RelPath: "movie.mkv", Size: 5000 * mb}, store.File{RelPath: "Sample/movie.avi", Size: 45 * mb}, store.FileActionDelete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := []store.File{tc.main, tc.extra}
			applyDecisions(files, []ai.FileDecision{
				decide(tc.main.RelPath, ai.ActionMove), decide(tc.extra.RelPath, ai.ActionDelete),
			}, "/lib")
			if files[1].Action != tc.want {
				t.Errorf("action = %q, want %q", files[1].Action, tc.want)
			}
		})
	}
}

func TestDecisionForAnotherFileNeverDeletes(t *testing.T) {
	files := []store.File{{RelPath: "a/info.txt"}, {RelPath: "b/info.txt"}}
	applyDecisions(files, []ai.FileDecision{decide("a/info.txt", ai.ActionDelete)}, "/lib")
	if files[1].Action != store.FileActionKeep {
		t.Errorf("b/info.txt inherited a delete meant for another file: %+v", files[1])
	}
}

func TestEmptyFolderPlanKeepsLateFiles(t *testing.T) {
	eng, st, dir := testEngine(t)
	src := filepath.Join(dir, "src", "Late")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	item := saveItem(t, st, src, store.File{RelPath: "", Action: store.FileActionDelete})
	writeTestFile(t, filepath.Join(src, "sub", "movie.mkv"), "arrived later")

	if err := eng.ApplyPlan(t.Context(), item.ID); err == nil {
		t.Error("expected the plan to refuse a folder that is no longer empty")
	}
	wantContent(t, filepath.Join(src, "sub", "movie.mkv"), "arrived later")
}

func TestEmptyFolderPlanRemovesEmptyTree(t *testing.T) {
	eng, st, dir := testEngine(t)
	src := filepath.Join(dir, "src", "Empty")
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	item := saveItem(t, st, src, store.File{RelPath: "", Action: store.FileActionDelete})
	if err := eng.ApplyPlan(t.Context(), item.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Error("empty folder should be removed")
	}
}

func TestFinalizeKeepsUnprocessedFiles(t *testing.T) {
	eng, _, dir := testEngine(t)
	src := filepath.Join(dir, "src", "Pack")
	writeTestFile(t, filepath.Join(src, "sub", "review.mkv"), "undecided")
	eng.finalize(t.Context(), &store.Item{SourcePath: src, Files: []store.File{
		{RelPath: "sub/review.mkv", Action: store.FileActionKeep},
	}})
	wantContent(t, filepath.Join(src, "sub", "review.mkv"), "undecided")
}

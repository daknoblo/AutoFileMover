// Package engine orchestrates the detection, AI classification and moving of
// downloaded media items.
package engine

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"

	"github.com/daknoblo/AutoFileMover/internal/ai"
	"github.com/daknoblo/AutoFileMover/internal/config"
	"github.com/daknoblo/AutoFileMover/internal/foundry"
	"github.com/daknoblo/AutoFileMover/internal/mover"
	"github.com/daknoblo/AutoFileMover/internal/scanner"
	"github.com/daknoblo/AutoFileMover/internal/store"
)

// Engine ties the store, AI client and filesystem together.
type Engine struct {
	store *store.Store
	cfg   config.Config
	log   *slog.Logger
	// foundry resolves the AI endpoint and the selectable deployments from
	// Azure when an identity is configured. It is shared with the web layer so
	// the settings page and a scan see the same cached discovery.
	foundry *foundry.Provider
	// locks serializes work per item (keyed by source path) so a slow scan,
	// AI call or file operation on one item never blocks actions on another.
	locks *itemLocks
	// scanMu serializes whole scans against each other without blocking the
	// per-item locks, so at most one ProcessSource runs at a time.
	scanMu sync.Mutex

	progMu sync.Mutex
	prog   Progress
}

// New creates a new engine.
func New(st *store.Store, cfg config.Config, log *slog.Logger) *Engine {
	return &Engine{store: st, cfg: cfg, log: log,
		foundry: foundry.NewProvider(cfg.Foundry), locks: newItemLocks()}
}

// Foundry returns the shared Azure discovery provider.
func (e *Engine) Foundry() *foundry.Provider { return e.foundry }

// aiConfig resolves the effective chat configuration. In Foundry mode the
// endpoint and the sampling constraints come from the discovered deployment,
// and a short-lived token replaces the stored API key.
func (e *Engine) aiConfig(ctx context.Context, settings store.AppSettings) (ai.Config, error) {
	if !e.foundry.Enabled() {
		// A known reasoning model skips the temperature from the first call; the
		// client's runtime retry still covers every name this table does not know.
		return ai.Config{Logger: e.log,
			BaseURL: settings.AIBaseURL, APIKey: settings.AIAPIKey,
			Model: settings.AIModel, APIVersion: settings.AIAPIVersion,
			Reasoning: foundry.KnownReasoning(settings.AIModel)}, nil
	}
	snapshot, err := e.foundry.Catalog(ctx, false)
	if err != nil {
		return ai.Config{}, err
	}
	cfg, err := foundryConfig(snapshot, settings.AIAccount, settings.AIModel)
	if err != nil {
		return ai.Config{}, err
	}
	if _, _, listed, _ := snapshot.Resolve(settings.AIAccount, cfg.Model); !listed {
		e.log.Warn("selected deployment is not in the Azure catalog; using it anyway",
			"deployment", cfg.Model, "account", settings.AIAccount)
	}
	cfg.Logger, cfg.Authorize = e.log, e.foundry.Authorize
	return cfg, nil
}

// foundryConfig turns a discovery result and the stored selection into a chat
// configuration. The request goes to the endpoint of the account that holds the
// deployment, which can differ from the configured anchor account. The catalog
// is a convenience list, not an authority: a deployment it does not mention is
// still used, because only Azure can decide whether a call succeeds and a stale
// listing must never block a valid choice.
func foundryConfig(snapshot foundry.Snapshot, account, selected string) (ai.Config, error) {
	model := strings.TrimSpace(selected)
	if model == "" {
		return ai.Config{}, fmt.Errorf("select an Azure Foundry chat deployment in the settings")
	}
	target, deployment, listed, err := snapshot.Resolve(account, model)
	if err != nil {
		return ai.Config{}, err
	}
	if target.Endpoint == "" {
		return ai.Config{}, fmt.Errorf("the Azure endpoint has not been discovered yet; reload the deployments in the settings")
	}
	cfg := ai.Config{BaseURL: target.Endpoint, Model: model}
	// An unlisted deployment has unknown sampling constraints, so its default
	// temperature is kept rather than risking a rejected request.
	cfg.Reasoning = true
	if listed {
		cfg.Reasoning = deployment.Reasoning
	}
	return cfg, nil
}

// AIClient builds the chat client for the given settings. It reports why no
// usable endpoint could be resolved, so the settings page can show the reason.
func (e *Engine) AIClient(ctx context.Context, settings store.AppSettings) (*ai.Client, error) {
	cfg, err := e.aiConfig(ctx, settings)
	if err != nil {
		return nil, err
	}
	return ai.New(cfg), nil
}

// scanContext caches the per-scan inputs that would otherwise be re-loaded from
// the database and re-read from disk for every candidate: the application
// settings, the target libraries and a single reusable AI client. Folder notes
// and each library's sub-folder listing are loaded lazily on first use, so a
// scan that classifies nothing pays no extra I/O. A scanContext is used by a
// single goroutine at a time (scans are serialized by e.scanMu), so it needs no
// lock. No code path creates a new library sub-folder during a scan, which keeps
// the memoized sub-folder listing consistent for the whole scan.
type scanContext struct {
	settings store.AppSettings
	libs     []store.Library
	client   *ai.Client

	notes       map[string]string   // folder path -> description (loaded lazily)
	notesLoaded bool                // whether notes has been loaded
	subs        map[string][]string // library path -> immediate sub-folder names
}

// newScanContext loads the settings, libraries and AI client once for a scan.
func (e *Engine) newScanContext(ctx context.Context) (*scanContext, error) {
	settings, err := e.store.LoadAppSettings(ctx)
	if err != nil {
		return nil, err
	}
	libs, err := e.store.ListLibraries(ctx)
	if err != nil {
		return nil, err
	}
	// A failing Azure discovery must not abort the scan: detection and the
	// review queue keep working, and the unconfigured client simply routes
	// every candidate to manual review.
	client, err := e.AIClient(ctx, settings)
	if err != nil {
		e.log.Warn("resolve ai endpoint", "err", err)
		client = ai.New(ai.Config{Logger: e.log})
	}
	return &scanContext{
		settings: settings,
		libs:     libs,
		client:   client,
		subs:     map[string][]string{},
	}, nil
}

// folderNotes returns the folder-note map, loading it once on first use.
func (sc *scanContext) folderNotes(ctx context.Context, e *Engine) map[string]string {
	if !sc.notesLoaded {
		notes, err := e.store.FolderNotesByPath(ctx)
		if err != nil {
			e.log.Warn("load folder notes", "err", err)
			notes = map[string]string{}
		}
		sc.notes = notes
		sc.notesLoaded = true
	}
	return sc.notes
}

// subfolders returns (and memoizes) the immediate sub-directory names of a
// library path so each library's directory is read at most once per scan.
func (sc *scanContext) subfolders(libPath string) []string {
	if v, ok := sc.subs[libPath]; ok {
		return v
	}
	v := listSubfolders(libPath)
	sc.subs[libPath] = v
	return v
}

// ProcessAll scans every configured source folder. It returns early if ctx is
// cancelled so a shutdown is not delayed by a full scan.
func (e *Engine) ProcessAll(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	sources, err := e.store.ListSources(ctx)
	if err != nil {
		e.log.Error("list sources", "err", err)
		return
	}
	if len(sources) == 0 {
		e.log.Warn("scan: no source folder configured")
		return
	}
	e.log.Info("scan started", "sources", len(sources))
	for _, src := range sources {
		if ctx.Err() != nil {
			return
		}
		e.ProcessSource(ctx, src.Path)
	}
	e.log.Info("scan finished")
}

// ProcessSource scans a single source folder and processes stable candidates.
func (e *Engine) ProcessSource(ctx context.Context, sourcePath string) {
	// Serialize scans against each other. Individual candidates take their own
	// per-item lock below, so user actions on other items never wait for a scan.
	e.scanMu.Lock()
	defer e.scanMu.Unlock()

	sc, err := e.newScanContext(ctx)
	if err != nil {
		e.log.Error("scan setup", "path", sourcePath, "err", err)
		return
	}
	e.beginScan()
	defer e.finishProgress()
	if err := e.reconcileSource(ctx, sourcePath); err != nil {
		e.log.Error("reconcile source", "path", sourcePath, "err", err)
		return
	}
	candidates, err := scanner.ScanSource(sourcePath, sc.settings.IgnorePatterns)
	if err != nil {
		e.log.Error("scan source", "path", sourcePath, "err", err)
		return
	}
	e.log.Info("scanning source", "path", sourcePath, "candidates", len(candidates))
	e.setPhase(PhaseClassifying)
	e.setTotal(len(candidates))
	for i, c := range candidates {
		if ctx.Err() != nil {
			return
		}
		e.updateProgress(i, c.Name)
		if !c.IsStable(e.cfg.StabilityWindow) {
			e.log.Info("candidate not yet stable, skipping", "name", c.Name)
			continue
		}
		if c.SkippedFiles > 0 {
			e.log.Warn("candidate listing incomplete", "name", c.Name, "skipped", c.SkippedFiles)
			continue
		}
		release, lerr := e.locks.acquire(ctx, c.Path)
		if lerr != nil {
			return
		}
		perr := e.processCandidate(ctx, sc, c, sourcePath)
		release()
		if perr != nil {
			e.log.Error("process candidate", "path", c.Path, "err", perr)
		}
	}
}

func (e *Engine) processCandidate(ctx context.Context, sc *scanContext, c scanner.Candidate, sourcePath string) error {
	// Candidates may have waited behind another item's AI call or a queued move.
	fresh, err := scanner.Inspect(c.Path)
	if err != nil {
		return err
	}
	if fresh.SkippedFiles > 0 {
		return fmt.Errorf("incomplete file listing for %s", c.Path)
	}
	if !fresh.IsStable(e.cfg.StabilityWindow) {
		return nil
	}
	c = fresh
	existing, err := e.store.FindItemBySource(ctx, c.Path)
	if err != nil {
		return err
	}

	settings := sc.settings
	aiConfigured := sc.client.Configured()

	if existing != nil {
		switch existing.Status {
		case store.StatusError:
			// A previous classification failed. Do NOT re-query the AI endpoint on
			// every scan — that would hammer a failing endpoint indefinitely. Leave
			// the item in error so it can be retried explicitly ("KI-Abgleich") or
			// resolved by setting a target by hand during review.
			return nil
		case store.StatusPendingReview:
			// Re-classify in the background only if it was never classified yet
			// (e.g. detected before the AI endpoint was configured) AND an AI
			// endpoint is available. Otherwise keep the item as-is so a manually
			// edited plan is never wiped by a re-scan.
			if existing.DetectedType != "" || !aiConfigured {
				return nil
			}
		default:
			// Already moved/confirmed/rejected. If the source folder now holds no
			// files at all (only the empty sub-folders left behind after its
			// videos were moved out), clean those leftovers up.
			if len(c.Files) == 0 && !settings.DryRun {
				if err := mover.RemoveEmptyDirs(ctx, c.Path); err != nil {
					e.log.Warn("cleanup empty leftover", "path", c.Path, "err", err)
				} else {
					e.log.Info("removed empty leftover folder", "path", c.Path)
				}
			}
			return nil
		}
	}

	libs := sc.libs

	item := &store.Item{
		SourcePath: c.Path,
		Name:       c.Name,
		Files:      c.Files,
		Status:     store.StatusPendingReview,
	}
	if existing != nil {
		item.ID = existing.ID
	}

	// Empty folders carry no files to classify. Surface them as a single
	// deletable entry instead of spending an AI call on them.
	if len(c.Files) == 0 {
		item.DetectedType = "empty"
		item.Probability = 0
		item.Files = []store.File{{
			RelPath: "",
			Action:  store.FileActionDelete,
			Reason:  "empty folder",
		}}
		item.Reasoning = "empty folder"
		return e.store.UpsertItem(ctx, item)
	}

	if !aiConfigured {
		item.Reasoning = "AI endpoint not configured; queued for manual review"
		return e.store.UpsertItem(ctx, item)
	}

	res, err := sc.client.Classify(ctx, e.buildRequest(ctx, sc, c.Name, c.Files, sourcePath))
	if err != nil {
		item.Status = store.StatusError
		item.ErrorMessage = err.Error()
		if uerr := e.store.UpsertItem(ctx, item); uerr != nil {
			e.log.Error("persist classify error", "name", c.Name, "err", uerr)
		}
		return fmt.Errorf("classify: %w", err)
	}

	item.DetectedType = res.Type
	item.Probability = res.Confidence
	item.Reasoning = res.Reasoning
	item.AIRaw = fmt.Sprintf("type=%s library=%s series_folder=%s title=%s confidence=%.3f",
		res.Type, res.Library, res.SeriesFolder, res.Title, res.Confidence)

	mv, del, keep := countActions(res.Files)
	e.log.Info("classified item", "name", c.Name, "type", res.Type, "library", res.Library,
		"series_folder", res.SeriesFolder, "confidence", res.Confidence,
		"files", len(res.Files), "move", mv, "delete", del, "keep", keep)

	lib, destDir, ok, reason := e.resolveTarget(res, libs)
	if ok && lib != nil {
		id := lib.ID
		item.TargetLibraryID = &id
		item.TargetPath = destDir
		item.SuggestedLibraryID = nil
		item.SuggestedFolder = ""
	} else {
		if reason != "" {
			item.Reasoning = strings.TrimSpace(item.Reasoning + " | " + reason)
		}
		e.suggestFolder(item, lib, res)
	}

	// Map the per-file AI decisions onto the scanned files and resolve a target
	// path for every file that should move.
	e.applyAndDetect(item.Files, res.Files, destDir)

	canAuto := settings.AutoMove && ok && res.Confidence >= settings.Threshold &&
		hasMovable(item.Files) && !anyUnresolvedConflict(item.Files) &&
		certainDeletes(item.Files, settings.Threshold) && !anyUndecidedVideo(item.Files)
	if !canAuto {
		item.Status = store.StatusPendingReview
		return e.store.UpsertItem(ctx, item)
	}

	// What-if mode: confident enough, but do not touch the filesystem.
	if settings.DryRun {
		item.Status = store.StatusPendingReview
		item.Reasoning = strings.TrimSpace("[What-If] würde automatisch ausführen → " + destDir + " | " + item.Reasoning)
		e.log.Info("what-if: would auto-process", "name", c.Name, "dest", destDir, "confidence", res.Confidence)
		return e.store.UpsertItem(ctx, item)
	}

	// Confident enough: execute the per-file plan now.
	item.Status = store.StatusMoving
	if err := e.store.UpsertItem(ctx, item); err != nil {
		return err
	}
	if err := e.executePlan(ctx, item, false); err != nil {
		item.Status = store.StatusError
		item.ErrorMessage = err.Error()
		return e.store.UpsertItem(ctx, item)
	}
	item.Status = store.StatusAutoMoved
	item.ErrorMessage = ""
	e.log.Info("auto-processed item", "name", c.Name, "dest", destDir, "confidence", res.Confidence)
	return e.store.UpsertItem(ctx, item)
}

// certainDeletes reports whether every planned deletion reaches threshold on its
// own. The confidence in the title says nothing about the individual file.
func certainDeletes(files []store.File, threshold float64) bool {
	for i := range files {
		if !files[i].Done && files[i].Action == store.FileActionDelete && files[i].Probability < threshold {
			return false
		}
	}
	return true
}

// ApplyPlan carries out every planned move/delete for an item, then removes the
// emptied source folder. Used by the "Alles ausführen" button after review.
func (e *Engine) ApplyPlan(ctx context.Context, id int64) error {
	item, release, err := e.lockItemByID(ctx, id)
	if err != nil {
		return err
	}
	defer release()

	if settings, err := e.store.LoadAppSettings(ctx); err == nil && settings.DryRun {
		return ErrDryRun
	}
	if !pendingWork(item.Files) {
		return ErrNothingToDo
	}
	if anyUnresolvedMove(item.Files) {
		return ErrNoTarget
	}
	if err := ensureTargetDirsExist(item.Files); err != nil {
		return err
	}
	// Conflict detection is queued rather than run when the user picks a target,
	// so the state loaded here may predate the latest destination. Re-scan under
	// the item lock: this runs in the worker, where blocking on the share is
	// expected, and it is the authoritative check that no collision slips through
	// unreviewed because the background scan had not caught up yet.
	e.detectConflicts(item.Files)
	if anyUnresolvedConflict(item.Files) {
		if uerr := e.store.UpsertItem(ctx, item); uerr != nil {
			e.log.Error("persist detected conflicts", "id", id, "err", uerr)
		}
		return ErrUnresolvedConflict
	}
	if uerr := e.store.UpdateItemStatus(ctx, id, store.StatusMoving, ""); uerr != nil {
		e.log.Warn("update status to moving", "id", id, "err", uerr)
	}
	e.startPhase(PhaseMoving, countPending(item.Files))
	defer e.finishProgress()
	if err := e.executePlan(ctx, item, true); err != nil {
		if uerr := e.store.UpdateItemStatus(ctx, id, store.StatusError, err.Error()); uerr != nil {
			e.log.Error("persist plan error", "id", id, "err", uerr)
		}
		return err
	}
	item.Status = store.StatusConfirmed
	item.ErrorMessage = ""
	e.log.Info("plan applied", "name", item.Name)
	return e.store.UpsertItem(ctx, item)
}

// ReclassifyItem re-runs the AI classification for an existing review item and
// updates the suggested per-file actions and target WITHOUT executing anything.
// Progress is reported on the same status channel as a scan.
func (e *Engine) ReclassifyItem(ctx context.Context, id int64) error {
	item, release, err := e.lockItemByID(ctx, id)
	if err != nil {
		return err
	}
	defer release()

	c, err := scanner.Inspect(item.SourcePath)
	if err != nil {
		return err
	}
	if c.SkippedFiles > 0 {
		return fmt.Errorf("incomplete file listing for %s", item.SourcePath)
	}
	item.Files = reconcileFiles(item.Files, c.Files)
	hasReal := false
	for _, f := range item.Files {
		if f.RelPath != "" && !f.Done {
			hasReal = true
			break
		}
	}
	if !hasReal {
		return ErrNothingToClassify
	}

	sc, err := e.newScanContext(ctx)
	if err != nil {
		return err
	}
	if !sc.client.Configured() {
		return ErrAINotConfigured
	}

	e.beginScan()
	e.setPhase(PhaseClassifying)
	e.setTotal(1)
	defer e.finishProgress()
	e.updateProgress(0, item.Name)

	sourcePath := filepath.Dir(item.SourcePath)
	res, err := sc.client.Classify(ctx, e.buildRequest(ctx, sc, item.Name, c.Files, sourcePath))
	if err != nil {
		return fmt.Errorf("classify: %w", err)
	}

	item.DetectedType = res.Type
	item.Probability = res.Confidence
	item.Reasoning = res.Reasoning
	item.AIRaw = fmt.Sprintf("type=%s library=%s series_folder=%s title=%s confidence=%.3f",
		res.Type, res.Library, res.SeriesFolder, res.Title, res.Confidence)

	lib, destDir, ok, _ := e.resolveTarget(res, sc.libs)
	if ok && lib != nil {
		lid := lib.ID
		item.TargetLibraryID = &lid
		item.TargetPath = destDir
		item.SuggestedLibraryID = nil
		item.SuggestedFolder = ""
	} else {
		item.TargetLibraryID = nil
		item.TargetPath = ""
		e.suggestFolder(item, lib, res)
	}
	e.applyAndDetect(item.Files, res.Files, destDir)
	item.Status = store.StatusPendingReview
	item.ErrorMessage = ""
	mv, del, keep := countActions(res.Files)
	e.log.Info("reclassified item", "name", item.Name, "type", res.Type, "library", res.Library,
		"series_folder", res.SeriesFolder, "confidence", res.Confidence,
		"files", len(res.Files), "move", mv, "delete", del, "keep", keep)
	return e.store.UpsertItem(ctx, item)
}

// countActions tallies the AI per-file decisions by action for logging.
func countActions(files []ai.FileDecision) (move, del, keep int) {
	for _, f := range files {
		switch f.Action {
		case ai.ActionMove:
			move++
		case ai.ActionDelete:
			del++
		default:
			keep++
		}
	}
	return
}

package localmodels

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"
)

const kitLifecycleSchema = "localmodels.model-lifecycle/v1"

// Select once from the installed package. A broken lifecycle operation must
// never start a second, legacy teardown against a partially stopped Kit.
func (t *Tool) ownsLifecycle() bool { return t.hasModule("model_lifecycle.py") }

type lifecycleRequest struct {
	Schema          string   `json:"schema,omitempty"`
	Action          string   `json:"action"`
	BaseDir         string   `json:"base_dir,omitempty"`
	Selector        string   `json:"selector,omitempty"`
	Fallback        string   `json:"fallback,omitempty"`
	Busy            []string `json:"busy,omitempty"`
	FoundationsRoot string   `json:"foundations_root,omitempty"`
	KeepController  bool     `json:"keep_controller,omitempty"`
}

// The supervisor and the offline Desktop quit path use the same private
// entry point. Independent HTTP clients have no lifecycle authority.
func (t *Tool) runLifecycle(ctx context.Context, client *KitClient, env map[string]string, tempDir string, req lifecycleRequest, result any) error {
	started := time.Now()
	var out []byte
	var code int
	var err error
	if t.hasManagement() {
		if client == nil {
			var closeSession func()
			client, closeSession, err = t.managementSession(ctx, env)
			if err != nil {
				return err
			}
			defer closeSession()
		}
		if req.FoundationsRoot == FoundationsRoot(t.StateDirectory) {
			req.FoundationsRoot = ""
		}
		out, code, err = client.runManagement(ctx, lifecycleActions, req)
	} else {
		out, code, err = t.legacyLifecycle(ctx, env, tempDir, req)
	}
	slog.Info("local_models.kit_lifecycle", "action", req.Action, "duration_ms", time.Since(started).Milliseconds(), "exit_code", code, "canceled", ctx.Err() != nil)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("Kit %s exited %d", req.Action, code)
	}
	var reply struct {
		Schema string
		Result json.RawMessage
	}
	if json.Unmarshal(out, &reply) != nil || reply.Schema != kitLifecycleSchema || len(reply.Result) == 0 || reply.Result[0] != '{' {
		return errors.New("invalid Kit lifecycle response")
	}
	return json.Unmarshal(reply.Result, result)
}

func (t *Tool) legacyLifecycle(ctx context.Context, env map[string]string, tempDir string, req lifecycleRequest) ([]byte, int, error) {
	req.Schema, req.BaseDir = kitLifecycleSchema, t.BaseDirectory
	input, err := json.Marshal(req)
	if err != nil {
		return nil, -1, err
	}
	args := []string{"-P", "-s", "-S", "-m", "localmodels.model_lifecycle"}
	out, _, code, err := t.runBuffered(ctx, env, tempDir, "kit-lifecycle", maxEventLine, args, input)
	return out, code, err
}

func (l *Library) restoreManaged(ctx context.Context, tool *Tool, gen uint64, opts RestoreOptions, source *OverlayState, planID string) (RestoreResult, error) {
	req := lifecycleRequest{Action: "restore"}
	selected := source.UsesLocalKit() || (source == nil && planID != "")
	l.mu.Lock()
	for id := range l.unloading {
		req.Busy = append(req.Busy, id)
	}
	for id := range l.jobs {
		req.Busy = append(req.Busy, id)
	}
	l.mu.Unlock()
	if selected {
		req.Fallback = planID
		if source != nil {
			req.Selector = NormalizeLocalPiModel(source.RuntimeModel)
		}
	}
	var client *KitClient
	var deferred []string
	// Kit may have pending resume entries even without a selected model.
	// Reconcile an interrupted commit before either form of restore.
	if jobs := l.weights.commits(); selected || len(jobs) > 0 {
		defer l.holdKit()()
		var err error
		client, err = l.modelClient(ctx, tool, gen)
		if err != nil {
			return RestoreResult{}, err
		}
		// Only the selected model may consume the startup window. Other
		// unresolved jobs remain fenced in Kit's shared resume list.
		var model string
		if selected && l.weights != nil && l.weights.pending(l.now(), true) {
			if req.Selector == "" {
				model = req.Fallback
			} else if _, record, found := findDiskModelByPiModel(tool.StateDirectory, req.Selector); found {
				model = record.ID
			}
		}
		for id := range jobs {
			if id != model {
				deferred = append(deferred, id)
				req.Busy = append(req.Busy, id)
			}
		}
		if model != "" {
			intent := &weightRestoreIntent{request: req, gen: gen, model: model}
			l.mu.Lock()
			l.weightRestore = intent
			l.mu.Unlock()
			err = l.beforeWeightRestore(ctx, client, gen, model)
			grant := l.weights.commits()[model]
			current := intent.matchesSelection(tool.StateDirectory)
			l.mu.Lock()
			withdrawn := intent.withdrawn
			superseded := !current || l.weightRestore != intent
			if l.weightRestore == intent {
				if !superseded && err != nil && ctx.Err() == nil && grant.CommitID != "" {
					intent.jobID = grant.CommitID
				} else {
					l.weightRestore = nil
				}
			}
			l.mu.Unlock()
			for _, id := range withdrawn {
				withdrawWeightResume(tool.StateDirectory, id)
				req.Busy = append(req.Busy, id)
			}
			if superseded {
				// We already hold the offline lock. Withdraw before an owner
				// Stop blocked on that lock can race the normal restore.
				withdrawWeightResume(tool.StateDirectory, model)
				if queued, _ := ReadResumeLocalModels(tool.StateDirectory); len(queued) == 0 || ctx.Err() != nil {
					return RestoreResult{}, ctx.Err()
				}
				req.Selector, req.Fallback = "", ""
				req.Busy = append(req.Busy, model)
				err = nil
			}
		}
		// Failed rows do not trigger job polling. Re-read status while Kit
		// takes over pending loads from a previous owner.
		if ctx.Err() == nil {
			l.scheduleBackgroundRefresh()
		}
		if err != nil {
			return RestoreResult{}, err
		}
	}
	var result RestoreResult
	if err := l.restoreQueued(ctx, tool, client, req, deferred, &result); err != nil {
		if ctx.Err() == nil {
			l.scheduleBackgroundRefresh()
		}
		return result, err
	}
	active := append(append([]string(nil), result.AlreadyHealthy...), result.Restored...)
	return l.finishRestore(ctx, opts, tool.StateDirectory, planID, active, result)
}

// A busy entry can be consumed by Kit when the original worker is no
// longer visible. Keep only previously queued warmups that this pass
// deliberately skipped for a weight operation. The lifecycle lock spans
// the snapshots and the restore, including any competing owner Stop.
func (l *Library) restoreQueued(ctx context.Context, tool *Tool, client *KitClient, req lifecycleRequest, deferred []string, result *RestoreResult) error {
	var queued []string
	if len(deferred) > 0 {
		queued, _ = ReadResumeLocalModels(tool.StateDirectory)
	}
	if err := tool.runLifecycle(ctx, client, l.environment, l.jobDirectory, req, result); err != nil {
		return err
	}
	keep := slices.DeleteFunc(queued, func(id string) bool {
		return !slices.Contains(deferred, id) || !slices.Contains(result.Skipped, id)
	})
	if len(keep) == 0 {
		return nil
	}
	remaining, ok := ReadResumeLocalModels(tool.StateDirectory)
	if ok && len(remaining) == 0 {
		return nil
	}
	keep = slices.DeleteFunc(keep, func(id string) bool { return slices.Contains(remaining, id) })
	return persistResumeModels(tool.StateDirectory, keep, false)
}

// Keep only the startup request that was blocked by this exact receipt.
// A new startup reads the persisted job ID and the current selection afresh.
type weightRestoreIntent struct {
	withdrawn []string
	request   lifecycleRequest
	model     string
	jobID     string
	gen       uint64
}

func (intent *weightRestoreIntent) matchesSelection(dir string) bool {
	source := ReadOverlay(dir)
	if selector := intent.request.Selector; selector != "" {
		return source.UsesLocalKit() && sameLocalPiModel(source.RuntimeModel, selector)
	}
	return (source == nil || (source.UsesLocalKit() && NormalizeLocalPiModel(source.RuntimeModel) == "")) && readSavedPlanModelID(dir) == intent.model
}

// Kit preserves a queued model while its switch owns admission. A newer
// owner choice withdraws just that warmup from Linger's shared resume list.
// The caller holds the offline lifecycle lock. Keep an explicit empty list
// so that startup cannot fall back to the model that was just stopped.
func withdrawWeightResume(dir, id string) {
	ids, ok := ReadResumeLocalModels(dir)
	if !ok || !slices.Contains(ids, id) {
		return
	}
	if err := WriteResumeLocalModels(dir, slices.DeleteFunc(ids, func(model string) bool { return model == id })); err != nil {
		slog.Warn("local_models.resume_withdraw_failed", "model", id, "error", err)
	}
}

func (l *Library) cancelWeightRestore(ctx context.Context, id string, deadline time.Time) {
	l.mu.Lock()
	if cancel := l.weightStarts[id]; cancel != nil {
		cancel()
	}
	intent := l.weightRestore
	selected := intent != nil && intent.model == id
	if selected {
		l.weightRestore = nil
	} else if intent != nil && intent.jobID == "" {
		// Kit considers every queued model even when only one is switching.
		intent.withdrawn = append(intent.withdrawn, id)
	}
	l.mu.Unlock()
	if intent == nil && l.weights.commits()[id].CommitID == "" {
		return
	}
	tool, gen := l.toolHandle.Snapshot()
	if tool == nil || intent != nil && gen != intent.gen {
		return
	}
	if !selected {
		if queued, _ := ReadResumeLocalModels(tool.StateDirectory); !slices.Contains(queued, id) {
			return
		}
	}
	// The startup holder observes cancellation before submitting restore.
	// Await its handoff so Stop itself does not race the offline commit.
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	unlock, err := AcquireOfflineLifecycleLock(ctx, tool.StateDirectory)
	if err != nil {
		return
	}
	defer unlock()
	withdrawWeightResume(tool.StateDirectory, id)
}

// A late receipt can complete the original warmup once. Never re-enter the
// startup scheduler or replay other resume entries from this callback.
func (l *Library) resumeWeightRestore(ctx context.Context, client *KitClient, gen uint64, id, jobID string) {
	l.mu.Lock()
	intent := l.weightRestore
	if intent == nil || intent.jobID != jobID || intent.gen != gen {
		l.mu.Unlock()
		return
	}
	busy := l.weightBusyLocked(false)
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		if l.weightRestore == intent {
			l.weightRestore = nil
		}
		l.mu.Unlock()
	}()
	if busy {
		return
	}
	tool := l.currentTool()
	if tool == nil || !l.lifecycleMu.TryLock() {
		return
	}
	defer l.lifecycleMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, l.ensureLoadTimeout)
	defer cancel()
	unlock, err := AcquireOfflineLifecycleLock(ctx, tool.StateDirectory)
	if err != nil {
		return
	}
	defer unlock()
	check, cancelCheck := context.WithTimeout(ctx, l.statusTimeout)
	defer cancelCheck()
	data, _, err := client.librarySnapshot(check)
	if err != nil {
		return
	}
	snapshot, err := mapStatus(data, l.now())
	if err != nil || !snapshot.Available {
		return
	}
	req := intent.request
	eligible := false
	for _, row := range snapshot.Models {
		if row.ID != id {
			req.Busy = append(req.Busy, row.ID)
			continue
		}
		eligible = row.State == "idle" && row.WeightUpdate == nil &&
			(sameLocalPiModel(row.PiModel, req.Selector) || req.Selector == "" && req.Fallback == id)
	}
	if !eligible || l.weightBusy(ctx, gen) {
		return
	}
	if !intent.matchesSelection(tool.StateDirectory) {
		withdrawWeightResume(tool.StateDirectory, id)
		return
	}
	l.mu.Lock()
	ready := l.weightRestore == intent && !l.weightBusyLocked(false) && ctx.Err() == nil
	if ready {
		l.weightRestore = nil
	}
	l.mu.Unlock()
	if !ready {
		return
	}
	var result RestoreResult
	if err := l.restoreQueued(ctx, tool, client, req, req.Busy, &result); err == nil && len(result.Restored) > 0 {
		l.runtimeChanged()
		l.catalogChanged()
	}
}

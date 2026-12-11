package transferfiles

// JFMIG-158: the Phase 1 folder walk used to deadlock once the chunk-builder queue was full of discovered folders,
// because every builder thread blocked on a send that only builder threads could drain.
//
// These tests drive the real folder-walk code (folderTraversalAction -> transferFolder -> handleFoundChildFolder)
// and runProducerConsumers against a mocked AQL endpoint that serves an in-memory tree, with tiny queue capacities
// so that the queues saturate. Every wait is bounded, so a regression fails fast instead of hanging the suite.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jfrog/gofrog/parallel"
	"github.com/jfrog/jfrog-cli-core/v2/artifactory/commands/transferfiles/api"
	"github.com/jfrog/jfrog-cli-core/v2/artifactory/commands/transferfiles/state"
	commonTests "github.com/jfrog/jfrog-cli-core/v2/common/tests"
	coreConfig "github.com/jfrog/jfrog-cli-core/v2/utils/config"
	corelog "github.com/jfrog/jfrog-cli-core/v2/utils/log"
	servicesUtils "github.com/jfrog/jfrog-client-go/artifactory/services/utils"
	"github.com/jfrog/jfrog-client-go/utils/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	saturationRepoKey = "keystone"
	// A healthy walk of these small trees takes well under a second. A deadlock never finishes.
	saturationWalkTimeout = 15 * time.Second
)

var aqlPathMatchRegex = regexp.MustCompile(`"path":\{"\$match":"([^"]*)"\}`)

// ---- In-memory repository tree served through the mocked AQL endpoint ----

type aqlTree struct {
	children map[string][]servicesUtils.ResultItem
	// Relative paths of all non-root folders, in creation order.
	folders []string
	// Relative paths of all files ("<folder>/<name>", the root folder being "."), in creation order.
	files []string
}

func newAqlTree() *aqlTree {
	return &aqlTree{children: map[string][]servicesUtils.ResultItem{}}
}

// addFolder adds a folder under 'parent' (a relative path, "." for the root) and returns the new folder's relative path.
func (tr *aqlTree) addFolder(parent, name string) string {
	tr.children[parent] = append(tr.children[parent], servicesUtils.ResultItem{Repo: saturationRepoKey, Path: parent, Name: name, Type: "folder"})
	rel := getFolderRelativePath(name, parent)
	tr.folders = append(tr.folders, rel)
	return rel
}

func (tr *aqlTree) addFile(parent, name string) {
	tr.children[parent] = append(tr.children[parent], servicesUtils.ResultItem{Repo: saturationRepoKey, Path: parent, Name: name, Type: "file", Size: 10})
	tr.files = append(tr.files, path.Join(parent, name))
}

func (tr *aqlTree) isEmptyFolder(rel string) bool {
	return len(tr.children[rel]) == 0
}

// descendantsOf returns rel and all the folders below it.
func (tr *aqlTree) foldersUnder(rel string) (result []string) {
	for _, folder := range tr.folders {
		if folder == rel || strings.HasPrefix(folder, rel+"/") {
			result = append(result, folder)
		}
	}
	return
}

// newWideFolderTree builds a folders-only tree: the root and every level-1 folder have 'width' sub-folders, level-2 folders are empty.
// width=30 gives the 931 folders of the customer repro.
func newWideFolderTree(width int) *aqlTree {
	tr := newAqlTree()
	for i := 0; i < width; i++ {
		l1 := tr.addFolder(".", fmt.Sprintf("d%04d", i))
		for j := 0; j < width; j++ {
			tr.addFolder(l1, fmt.Sprintf("d%04d", j))
		}
	}
	return tr
}

// newMixedTree builds a tree with files at every level, empty folders and a nested chain:
//
//	.            files f1,f2    folders a0..a4
//	a<i>         file  x        folders b0 (empty), b1 (empty), b2 (file y), b3 (folder c0 holding file z)
func newMixedTree() *aqlTree {
	tr := newAqlTree()
	tr.addFile(".", "f1")
	for i := 0; i < 5; i++ {
		a := tr.addFolder(".", fmt.Sprintf("a%d", i))
		tr.addFile(a, "x")
		tr.addFolder(a, "b0")
		tr.addFolder(a, "b1")
		b2 := tr.addFolder(a, "b2")
		tr.addFile(b2, "y")
		b3 := tr.addFolder(a, "b3")
		c0 := tr.addFolder(b3, "c0")
		tr.addFile(c0, "z")
	}
	tr.addFile(".", "f2")
	return tr
}

// ---- Mocked AQL endpoint ----

type aqlTreeServer struct {
	tree      *aqlTree
	details   *coreConfig.ServerDetails
	mu        sync.Mutex
	visits    map[string]int
	failPaths map[string]bool
	delay     time.Duration
	total     atomic.Int64
}

func newAqlTreeServer(t *testing.T, tree *aqlTree) *aqlTreeServer {
	srv := &aqlTreeServer{tree: tree, visits: map[string]int{}, failPaths: map[string]bool{}}
	testServer, details, _ := commonTests.CreateRtRestsMockServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.RequestURI != "/api/search/aql" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		body, _ := io.ReadAll(r.Body)
		rel := "."
		if m := aqlPathMatchRegex.FindStringSubmatch(string(body)); len(m) == 2 {
			rel = m[1]
		}
		srv.mu.Lock()
		srv.visits[rel]++
		fail := srv.failPaths[rel]
		delay := srv.delay
		srv.mu.Unlock()
		srv.total.Add(1)
		if delay > 0 {
			time.Sleep(delay)
		}
		if fail {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"errors":[{"status":400,"message":"injected AQL failure"}]}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		resp, err := json.Marshal(servicesUtils.AqlSearchResult{Results: srv.tree.children[rel]})
		assert.NoError(t, err)
		_, _ = w.Write(resp)
	})
	t.Cleanup(testServer.Close)
	srv.details = details
	return srv
}

func (srv *aqlTreeServer) setFailPath(rel string) {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	srv.failPaths[rel] = true
}

func (srv *aqlTreeServer) clearFailPaths() {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	srv.failPaths = map[string]bool{}
}

func (srv *aqlTreeServer) resetVisits() {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	srv.visits = map[string]int{}
	srv.total.Store(0)
}

func (srv *aqlTreeServer) visitedPaths() map[string]int {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	result := make(map[string]int, len(srv.visits))
	for k, v := range srv.visits {
		result[k] = v
	}
	return result
}

// ---- Fake uploader: records what the builders handed over ----

type recordingExecutor struct {
	mu sync.Mutex
	// Files handed to the uploader, keyed by "<folder>/<name>". Folder candidates are keyed by the folder's relative path.
	files      map[string]int
	candidates map[string]int
	nonEmpty   map[string]bool
	// If set, TransferFile blocks until it is closed or the context is done.
	gate    chan struct{}
	started atomic.Int64
	// If set, a transfer waiting on the gate is not released by the context ending, like the transfer of a large file.
	ignoreContext bool
	// If set, each transfer takes this long, so that the uploader queue builds up a backlog.
	work time.Duration
}

func newRecordingExecutor() *recordingExecutor {
	return &recordingExecutor{files: map[string]int{}, candidates: map[string]int{}, nonEmpty: map[string]bool{}}
}

func (e *recordingExecutor) TransferFile(ctx context.Context, candidate api.FileRepresentation) TransferResult {
	e.started.Add(1)
	if e.gate != nil {
		if e.ignoreContext {
			<-e.gate
		} else {
			select {
			case <-e.gate:
			case <-ctx.Done():
				return TransferResult{Candidate: candidate, Status: api.Fail, Err: ctx.Err()}
			}
		}
	}
	if e.work > 0 {
		time.Sleep(e.work)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if candidate.Name == "" {
		e.candidates[candidate.Path]++
		e.nonEmpty[candidate.Path] = candidate.NonEmptyDir
		if candidate.NonEmptyDir {
			return TransferResult{Candidate: candidate, Status: api.SkippedNonEmptyDir}
		}
		return TransferResult{Candidate: candidate, Status: api.Success}
	}
	e.files[path.Join(candidate.Path, candidate.Name)]++
	return TransferResult{Candidate: candidate, Status: api.Success, FileSize: candidate.Size}
}

func (e *recordingExecutor) fileTransferred(file string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.files[file] > 0
}

// ---- Walk harness ----

func setQueueCapacities(t *testing.T, builderCapacity, uploaderCapacity uint) {
	prevBuilder, prevUploader := builderQueueCapacity, uploaderQueueCapacity
	builderQueueCapacity, uploaderQueueCapacity = builderCapacity, uploaderCapacity
	t.Cleanup(func() { builderQueueCapacity, uploaderQueueCapacity = prevBuilder, prevUploader })
}

func setThreads(t *testing.T, builderThreads, uploaderThreads int) {
	prevBuilder, prevUploader := curChunkBuilderThreads, GetChunkUploaderThreads()
	curChunkBuilderThreads = builderThreads
	setChunkUploaderThreads(uploaderThreads)
	t.Cleanup(func() { curChunkBuilderThreads = prevBuilder; setChunkUploaderThreads(prevUploader) })
}

func initSaturationState(t *testing.T) *state.TransferStateManager {
	stateManager, cleanUp := state.InitStateTest(t)
	t.Cleanup(cleanUp)
	require.NoError(t, stateManager.SetRepoState(saturationRepoKey, 0, 0, false, true))
	return stateManager
}

type walkOutcome struct {
	actionErr    error
	executionErr error
}

// walkRun is one run of the Phase 1 folder walk, started the way doTransfer starts it: the walk's first action runs in
// its own goroutine, while runProducerConsumers blocks until both runners are done.
type walkRun struct {
	phase  *fullTransferPhase
	pc     *producerConsumerWrapper
	cancel context.CancelFunc
	done   chan walkOutcome
}

// walkOptions customizes the delayed-artifacts side of a walk.
type walkOptions struct {
	shouldDelayFunctions []shouldDelayUpload
	// Receives the files that were delayed. Defaults to an empty manager that is never written to.
	delayedArtifactsChannelMng *DelayedArtifactsChannelMng
	// If set, wraps the uploader runner after the producer-consumer wrapper was built.
	wrapUploader func(parallel.Runner) parallel.Runner
}

func startWalk(t *testing.T, stateManager *state.TransferStateManager, srv *aqlTreeServer, executor fileTransferExecutor) *walkRun {
	return startWalkWithOptions(t, stateManager, srv, executor, walkOptions{})
}

func startWalkWithOptions(t *testing.T, stateManager *state.TransferStateManager, srv *aqlTreeServer, executor fileTransferExecutor, options walkOptions) *walkRun {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	pcWrapper := newProducerConsumerWrapper()
	phase := &fullTransferPhase{phaseBase: phaseBase{
		context:                ctx,
		fileTransfer:           executor,
		stateManager:           stateManager,
		repoKey:                saturationRepoKey,
		srcRtDetails:           srv.details,
		pcDetails:              &pcWrapper,
		locallyGeneratedFilter: &locallyGeneratedFilter{enabled: false},
		startTime:              time.Now(),
	}}
	if options.wrapUploader != nil {
		pcWrapper.chunkUploaderProducerConsumer = options.wrapUploader(pcWrapper.chunkUploaderProducerConsumer)
	}
	run := &walkRun{phase: phase, pc: &pcWrapper, cancel: cancel, done: make(chan walkOutcome, 1)}

	delayedArtifactsChannelMng := options.delayedArtifactsChannelMng
	if delayedArtifactsChannelMng == nil {
		delayedArtifactsChannelMng = &DelayedArtifactsChannelMng{}
	}
	delayHelper := delayUploadHelper{shouldDelayFunctions: options.shouldDelayFunctions, delayedArtifactsChannelMng: delayedArtifactsChannelMng}
	errorsChannelMng := createErrorsChannelMng()
	go func() {
		var outcome walkOutcome
		actionDone := make(chan struct{})
		go func() {
			defer close(actionDone)
			outcome.actionErr = phase.folderTraversalAction(&pcWrapper, delayHelper, &errorsChannelMng)
		}()
		outcome.executionErr = runProducerConsumers(&pcWrapper, nil)
		<-actionDone
		run.done <- outcome
	}()
	return run
}

// wait returns false if the walk did not finish within saturationWalkTimeout.
func (run *walkRun) wait() (walkOutcome, bool) {
	select {
	case outcome := <-run.done:
		return outcome, true
	case <-time.After(saturationWalkTimeout):
		return walkOutcome{}, false
	}
}

// stop does what the Ctrl-C handler does: cancel the command's context, then stop the phase's producer-consumers.
func (run *walkRun) stop() {
	run.cancel()
	run.phase.StopGracefully()
}

// goroutineWithFrame reports whether a goroutine whose stack contains 'frame' exists.
func goroutineWithFrame(frame string) bool {
	buf := make([]byte, 1<<20)
	return strings.Contains(string(buf[:runtime.Stack(buf, true)]), frame)
}

// goroutineBlockedOnChannelSend reports whether a goroutine whose stack contains 'frame' is blocked sending on a channel.
func goroutineBlockedOnChannelSend(frame string) bool {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	for _, goroutine := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(goroutine, "chan send") && strings.Contains(goroutine, frame) {
			return true
		}
	}
	return false
}

func waitForCondition(timeout time.Duration, condition func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return condition()
}

func assertAllFoldersVisitedOnce(t *testing.T, tree *aqlTree, srv *aqlTreeServer) {
	visits := srv.visitedPaths()
	assert.Equal(t, len(tree.folders)+1, len(visits), "every folder, and the root, should be visited")
	for _, folder := range append([]string{"."}, tree.folders...) {
		assert.Equal(t, 1, visits[folder], "folder '%s' should be visited exactly once", folder)
	}
}

// assertEverythingHandedToUploaderOnce checks the uploader hand-offs: each file exactly once, and each non-root folder
// as an upload candidate exactly once (the candidate carries whether the folder is empty).
func assertEverythingHandedToUploaderOnce(t *testing.T, tree *aqlTree, executor *recordingExecutor) {
	executor.mu.Lock()
	defer executor.mu.Unlock()
	assert.Len(t, executor.files, len(tree.files))
	for _, file := range tree.files {
		assert.Equal(t, 1, executor.files[file], "file '%s' should be handed to the uploader exactly once", file)
	}
	assert.Len(t, executor.candidates, len(tree.folders))
	for _, folder := range tree.folders {
		assert.Equal(t, 1, executor.candidates[folder], "folder '%s' should be an upload candidate exactly once", folder)
		assert.Equal(t, !tree.isEmptyFolder(folder), executor.nonEmpty[folder], "wrong NonEmptyDir flag for folder '%s'", folder)
	}
}

// Every reservation of a place in the builder queue is given back once the walk is over.
func assertFolderQueueDrained(t *testing.T, run *walkRun) {
	assert.Zero(t, run.pc.folderQueue.pending.Load(), "every reserved place in the builder queue should have been released")
}

func assertRootCompleted(t *testing.T, stateManager *state.TransferStateManager) {
	root, err := stateManager.LookUpNode(".")
	require.NoError(t, err)
	completed, err := root.IsCompleted()
	require.NoError(t, err)
	assert.True(t, completed, "all snapshot nodes should be completed, so the root is completed")
}

// ---- CAP-1: the walk finishes whatever the ratio between the frontier and the builder queue capacity ----

func TestFolderWalkSaturatedBuilderQueueCompletes(t *testing.T) {
	// Width 30, depth 2: 931 folders and a frontier of 900 folders, against a queue of 10 and 4 builder threads.
	// Before the fix every builder thread blocked on the full queue after 4 folders.
	setQueueCapacities(t, 10, 1_000_000)
	setThreads(t, 4, 4)
	tree := newWideFolderTree(30)
	srv := newAqlTreeServer(t, tree)
	stateManager := initSaturationState(t)
	executor := newRecordingExecutor()

	run := startWalk(t, stateManager, srv, executor)
	outcome, finished := run.wait()
	require.True(t, finished, "folder walk deadlocked: visited %d of %d folders", len(srv.visitedPaths()), len(tree.folders)+1)
	assert.NoError(t, outcome.actionErr)
	assert.NoError(t, outcome.executionErr)
	assertAllFoldersVisitedOnce(t, tree, srv)
	assertEverythingHandedToUploaderOnce(t, tree, executor)
	assertRootCompleted(t, stateManager)
	assertFolderQueueDrained(t, run)
}

func TestFolderWalkSingleBuilderThreadAndCapacityOneCompletes(t *testing.T) {
	setQueueCapacities(t, 1, 1_000_000)
	setThreads(t, 1, 1)
	tree := newWideFolderTree(8)
	srv := newAqlTreeServer(t, tree)
	stateManager := initSaturationState(t)
	executor := newRecordingExecutor()

	run := startWalk(t, stateManager, srv, executor)
	outcome, finished := run.wait()
	require.True(t, finished, "folder walk deadlocked: visited %d of %d folders", len(srv.visitedPaths()), len(tree.folders)+1)
	assert.NoError(t, outcome.actionErr)
	assert.NoError(t, outcome.executionErr)
	assertAllFoldersVisitedOnce(t, tree, srv)
	assertRootCompleted(t, stateManager)
	assertFolderQueueDrained(t, run)
}

// Below saturation the walk behaves as before: every folder is queued, and the fallback is never reported.
func TestFolderWalkBelowSaturationDoesNotEngageFallback(t *testing.T) {
	buffer, stderrBuffer, previousLog := redirectLogToSafeBuffers()
	defer log.SetLogger(previousLog)
	setQueueCapacities(t, 100_000, 1_000_000)
	setThreads(t, 4, 4)
	tree := newWideFolderTree(10)
	srv := newAqlTreeServer(t, tree)
	stateManager := initSaturationState(t)
	executor := newRecordingExecutor()

	run := startWalk(t, stateManager, srv, executor)
	outcome, finished := run.wait()
	require.True(t, finished)
	assert.NoError(t, outcome.executionErr)
	assertAllFoldersVisitedOnce(t, tree, srv)
	assertEverythingHandedToUploaderOnce(t, tree, executor)
	assert.NotContains(t, buffer.String()+stderrBuffer.String(), "saturat")
	assertFolderQueueDrained(t, run)
}

// ---- CAP-2: inline handling transfers and records everything exactly like queued handling ----

func TestFolderWalkSaturatedTransfersEverythingExactlyOnce(t *testing.T) {
	for _, tc := range []struct {
		name            string
		builderCapacity uint
		threads         int
	}{
		{"capacity 1, 1 thread", 1, 1},
		{"capacity 3, 4 threads", 3, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setQueueCapacities(t, tc.builderCapacity, 1_000_000)
			setThreads(t, tc.threads, 4)
			tree := newMixedTree()
			srv := newAqlTreeServer(t, tree)
			stateManager := initSaturationState(t)
			executor := newRecordingExecutor()

			run := startWalk(t, stateManager, srv, executor)
			outcome, finished := run.wait()
			require.True(t, finished, "folder walk deadlocked: visited %d of %d folders", len(srv.visitedPaths()), len(tree.folders)+1)
			assert.NoError(t, outcome.actionErr)
			assert.NoError(t, outcome.executionErr)
			assertAllFoldersVisitedOnce(t, tree, srv)
			assertEverythingHandedToUploaderOnce(t, tree, executor)
			assertRootCompleted(t, stateManager)
		})
	}
}

// Delayed artifacts (files whose upload is postponed) are collected exactly like when the folders are queued.
func TestFolderWalkSaturatedDelayedArtifactsSameAsQueued(t *testing.T) {
	type outcome struct {
		delayed  []string
		uploaded map[string]int
	}
	walk := func(t *testing.T, builderCapacity uint) (result outcome) {
		setQueueCapacities(t, builderCapacity, 1_000_000)
		setThreads(t, 3, 3)
		tree := newMixedTree()
		srv := newAqlTreeServer(t, tree)
		stateManager := initSaturationState(t)
		executor := newRecordingExecutor()
		delayedMng := &DelayedArtifactsChannelMng{channel: make(chan api.FileRepresentation, 100)}
		options := walkOptions{
			delayedArtifactsChannelMng: delayedMng,
			shouldDelayFunctions:       []shouldDelayUpload{func(name string) bool { return name == "x" || name == "z" }},
		}
		run := startWalkWithOptions(t, stateManager, srv, executor, options)
		_, finished := run.wait()
		require.True(t, finished, "folder walk deadlocked")
		assertAllFoldersVisitedOnce(t, tree, srv)
		assertFolderQueueDrained(t, run)
		close(delayedMng.channel)
		for file := range delayedMng.channel {
			result.delayed = append(result.delayed, path.Join(file.Path, file.Name))
		}
		sort.Strings(result.delayed)
		executor.mu.Lock()
		defer executor.mu.Unlock()
		result.uploaded = executor.files
		return
	}
	var queued, saturated outcome
	t.Run("queued", func(t *testing.T) { queued = walk(t, 1_000_000) })
	t.Run("saturated", func(t *testing.T) { saturated = walk(t, 1) })

	assert.Len(t, queued.delayed, 10, "the 5 x files and the 5 z files should be delayed")
	assert.Equal(t, queued.delayed, saturated.delayed)
	assert.Equal(t, queued.uploaded, saturated.uploaded)
	for _, file := range append(queued.delayed, saturated.delayed...) {
		assert.Zero(t, saturated.uploaded[file], "delayed file '%s' should not be uploaded", file)
	}
}

func TestFolderWalkSaturatedResumeVisitsOnlyUnfinishedFolders(t *testing.T) {
	setQueueCapacities(t, 1, 1_000_000)
	setThreads(t, 1, 2)
	tree := newMixedTree()
	srv := newAqlTreeServer(t, tree)
	stateManager := initSaturationState(t)

	// First run: the AQL of folder a2 fails, so a2 stays unfinished while every other subtree completes.
	const unfinished = "a2"
	srv.setFailPath(unfinished)
	firstRun := startWalk(t, stateManager, srv, newRecordingExecutor())
	outcome, finished := firstRun.wait()
	require.True(t, finished, "first run deadlocked")
	require.Error(t, outcome.executionErr)
	require.NoError(t, stateManager.SaveStateAndSnapshots())

	// Second run resumes from the saved snapshot, and the AQL is healthy now.
	srv.clearFailPaths()
	srv.resetVisits()
	require.NoError(t, stateManager.SetRepoState(saturationRepoKey, 0, 0, false, false))
	require.True(t, stateManager.WasSnapshotLoaded(), "the snapshot of the first run should be loaded")
	executor := newRecordingExecutor()
	secondRun := startWalk(t, stateManager, srv, executor)
	outcome, finished = secondRun.wait()
	require.True(t, finished, "second run deadlocked")
	assert.NoError(t, outcome.executionErr)

	// Only the root, the unfinished folder and its descendants are explored again.
	expected := map[string]int{".": 1}
	for _, folder := range tree.foldersUnder(unfinished) {
		expected[folder] = 1
	}
	assert.Equal(t, expected, srv.visitedPaths())
	assertRootCompleted(t, stateManager)
}

// ---- CAP-3: a failing inline folder is reported through the errors queue, and its siblings are still visited ----

func TestFolderWalkSaturatedFolderErrorReportedAndSiblingsVisited(t *testing.T) {
	setQueueCapacities(t, 1, 1_000_000)
	setThreads(t, 1, 2)
	tree := newMixedTree()
	srv := newAqlTreeServer(t, tree)
	// a2 is the third folder found under the root: with a queue of 1 it is handled without the queue.
	const failing = "a2"
	srv.setFailPath(failing)
	stateManager := initSaturationState(t)

	run := startWalk(t, stateManager, srv, newRecordingExecutor())
	outcome, finished := run.wait()
	require.True(t, finished, "folder walk deadlocked")
	assert.NoError(t, outcome.actionErr)
	require.Error(t, outcome.executionErr, "the failing folder's error should come back through the errors queue")
	assert.Contains(t, outcome.executionErr.Error(), "AQL")

	visits := srv.visitedPaths()
	skippedAsDescendants := map[string]bool{}
	for _, folder := range tree.foldersUnder(failing) {
		skippedAsDescendants[folder] = true
	}
	for _, folder := range append([]string{"."}, tree.folders...) {
		switch {
		case folder == failing:
			assert.Equal(t, 1, visits[folder], "the failing folder is queried once")
		case skippedAsDescendants[folder]:
			assert.Zero(t, visits[folder], "folder '%s' is below the failing folder and cannot be reached", folder)
		default:
			assert.Equal(t, 1, visits[folder], "folder '%s' is not below the failing folder and should still be visited", folder)
		}
	}
}

// ---- CAP-4: a graceful stop never panics, and the run ends so the final save can run ----

func TestFolderWalkStopGracefullyWhileBuilderQueueSaturated(t *testing.T) {
	setQueueCapacities(t, 2, 1_000_000)
	setThreads(t, 2, 2)
	tree := newWideFolderTree(30)
	srv := newAqlTreeServer(t, tree)
	// Slow AQL keeps the walk in flight, with a frontier far above the queue capacity, while it is stopped.
	srv.delay = 10 * time.Millisecond
	stateManager := initSaturationState(t)
	executor := newRecordingExecutor()

	run := startWalk(t, stateManager, srv, executor)
	// Before the fix the walk is deadlocked after a couple of folders, so this wait times out and the stop below is
	// issued on a deadlocked walk, as in the customer's log.
	waitForCondition(2*time.Second, func() bool { return srv.total.Load() >= 20 })
	run.stop()

	_, finished := run.wait()
	require.True(t, finished, "the stopped walk did not return")
	assert.Less(t, len(srv.visitedPaths()), len(tree.folders)+1, "the walk should have been stopped before visiting all folders")

	// The final state and snapshot save runs after the stop.
	require.NoError(t, stateManager.SaveStateAndSnapshots())

	// A resumed run finishes the job.
	srv.delay = 0
	srv.resetVisits()
	require.NoError(t, stateManager.SetRepoState(saturationRepoKey, 0, 0, false, false))
	require.True(t, stateManager.WasSnapshotLoaded())
	resumedExecutor := newRecordingExecutor()
	resumed := startWalk(t, stateManager, srv, resumedExecutor)
	outcome, finished := resumed.wait()
	require.True(t, finished, "the resumed run deadlocked")
	assert.NoError(t, outcome.executionErr)
	assertRootCompleted(t, stateManager)
}

func TestFolderWalkStopGracefullyWhileBuilderBlockedOnFullUploaderQueue(t *testing.T) {
	// One uploader thread, stuck in a transfer, and an uploader queue of 1: the builder waits for room to hand over files.
	// Since JFMIG-159 it waits in the upload limiter (limit clamped to the capacity), and never blocks on the channel send.
	setQueueCapacities(t, 5, 1)
	setThreads(t, 2, 1)
	tree := newAqlTree()
	for i := 0; i < 20; i++ {
		tree.addFile(".", fmt.Sprintf("file%02d", i))
	}
	srv := newAqlTreeServer(t, tree)
	stateManager := initSaturationState(t)
	executor := newRecordingExecutor()
	executor.gate = make(chan struct{}) // never opened: the transfer only ends when the context is canceled

	run := startWalk(t, stateManager, srv, executor)
	require.True(t, waitForCondition(5*time.Second, func() bool { return executor.started.Load() >= 1 }), "the uploader never started a transfer")
	// Wait until a builder thread is waiting for room to hand a file over to the full uploader queue.
	require.True(t, waitForCondition(5*time.Second, func() bool { return goroutineWithFrame("(*uploadQueueLimiter).reserve") }),
		"no builder thread waiting on the full uploader queue")
	assert.False(t, goroutineBlockedOnChannelSend("handleFoundFile"), "the reservation should keep the hand-over from ever blocking on the channel")
	run.stop()

	_, finished := run.wait()
	require.True(t, finished, "the stopped walk did not return")
	require.NoError(t, stateManager.SaveStateAndSnapshots())
}

// ---- CAP-5: one Info line per phase run when the fallback engages ----

func TestFolderWalkSaturationFallbackLoggedOnce(t *testing.T) {
	buffer, stderrBuffer, previousLog := redirectLogToSafeBuffers()
	defer log.SetLogger(previousLog)
	setQueueCapacities(t, 3, 1_000_000)
	setThreads(t, 4, 4)
	tree := newWideFolderTree(12)
	srv := newAqlTreeServer(t, tree)
	stateManager := initSaturationState(t)

	run := startWalk(t, stateManager, srv, newRecordingExecutor())
	_, finished := run.wait()
	require.True(t, finished, "folder walk deadlocked")

	output := buffer.String() + stderrBuffer.String()
	assert.Equal(t, 1, strings.Count(output, "saturat"), "the fallback should be logged exactly once per phase run:\n%s", output)
	assert.Contains(t, output, "'"+saturationRepoKey+"'", "the line should name the repository")
	assert.Contains(t, output, "limit of 3", "the line should name the queue limit")
}

// safeBuffer is a bytes.Buffer that can be written by the walk's goroutines while the test reads it.
type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// redirectLogToSafeBuffers is tests.RedirectLogOutputToBuffer with buffers that are safe for concurrent writers.
func redirectLogToSafeBuffers() (outputBuffer, stderrBuffer *safeBuffer, previousLog log.Log) {
	outputBuffer, stderrBuffer = &safeBuffer{}, &safeBuffer{}
	previousLog = log.Logger
	newLog := log.NewLogger(corelog.GetCliLogLevel(), nil)
	newLog.SetOutputWriter(outputBuffer)
	newLog.SetLogsWriter(stderrBuffer, 0)
	log.SetLogger(newLog)
	return outputBuffer, stderrBuffer, previousLog
}

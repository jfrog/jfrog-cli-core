package transferfiles

// JFMIG-159: evidence that the cap on the upload backlog bounds the memory of the CLI process.
//
// The same wide tree is walked twice with every upload stalled: once with the real limit and once with a limit as large as the
// queue (what the code did before the cap). Each run waits until the walk can go no further, then reports the pending upload
// tasks and the live heap. The tree and the AQL test server are the same in both runs, so the difference is the backlog.

import (
	"fmt"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/jfrog/gofrog/parallel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	memoryTestFolders        = 100
	memoryTestFilesPerFolder = 5000
	memoryTestCapacity       = 1_000_000
)

type backlogMemoryResult struct {
	backlog     int64
	maxBacklog  int64
	heapInuseMB float64
}

func liveHeapMB() float64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return float64(m.HeapInuse) / (1 << 20)
}

// walkWideTreeWithStalledUploads runs the walk with the given limit, and returns once the backlog stops growing.
func walkWideTreeWithStalledUploads(t *testing.T, limit int64) backlogMemoryResult {
	setQueueCapacities(t, memoryTestCapacity, memoryTestCapacity)
	setThreads(t, 3, 2)
	setUploadQueueLimitOverride(t, limit)
	tree := newBacklogTree(memoryTestFolders, memoryTestFilesPerFolder)
	srv := newAqlTreeServer(t, tree)
	stateManager := initSaturationState(t)
	executor := newRecordingExecutor()
	executor.gate = make(chan struct{})
	executor.ignoreContext = true
	counter := &backlogCountingRunner{}
	// Measured from here, so that what earlier runs left alive and the tree itself do not count: only the walk's growth does.
	baselineMB := liveHeapMB()
	run := startWalkWithOptions(t, stateManager, srv, executor, walkOptions{
		wrapUploader: func(r parallel.Runner) parallel.Runner {
			counter.Runner = r
			return counter
		},
	})

	// Wait until the backlog has not changed for a while: the walk is blocked on the limit, or it has listed everything.
	require.True(t, waitForCondition(10*time.Second, func() bool { return executor.started.Load() == 2 }), "uploads never started")
	last, stableSince := int64(-1), time.Now()
	require.True(t, waitForCondition(60*time.Second, func() bool {
		if current := counter.backlog(); current != last {
			last, stableSince = current, time.Now()
		}
		return time.Since(stableSince) > time.Second
	}), "the backlog never settled")

	result := backlogMemoryResult{backlog: counter.backlog(), maxBacklog: counter.maxBacklog.Load(), heapInuseMB: liveHeapMB() - baselineMB}

	t.Logf("limit=%d settled: backlog=%d files in tree=%d", limit, result.backlog, len(tree.files))
	close(executor.gate)
	select {
	case <-run.done:
	case <-time.After(3 * time.Minute):
		t.Fatalf("the walk did not finish once the uploads drained: backlog=%d started=%d", counter.backlog(), executor.started.Load())
	}
	assertEverythingHandedToUploaderOnce(t, tree, executor)
	return result
}

func TestUploadBacklogMemoryWithAndWithoutTheCap(t *testing.T) {
	// Takes about 4 minutes, so it runs only on request: JFMIG159_MEMORY_EVIDENCE=1 go test -run TestUploadBacklogMemory -v
	if os.Getenv("JFMIG159_MEMORY_EVIDENCE") == "" {
		t.Skip("walks 500,000 files twice; set JFMIG159_MEMORY_EVIDENCE=1 to run")
	}
	totalFiles := int64(memoryTestFolders * memoryTestFilesPerFolder)
	capLimit := int64(max(GetChunkUploaderThreads(), 1)) * uploadBacklogPerThread
	_ = capLimit

	uncapped := walkWideTreeWithStalledUploads(t, memoryTestCapacity)
	capped := walkWideTreeWithStalledUploads(t, 2*uploadBacklogPerThread) // 2 uploader threads in this test

	t.Logf("files in the tree:      %d", totalFiles)
	t.Logf("without the cap:        backlog=%d  heap growth during the walk=%.1f MB", uncapped.backlog, uncapped.heapInuseMB)
	t.Logf("with the cap (%d):    backlog=%d  heap growth during the walk=%.1f MB", 2*uploadBacklogPerThread, capped.backlog, capped.heapInuseMB)
	t.Logf("heap saved by the cap:  %.1f MB", uncapped.heapInuseMB-capped.heapInuseMB)
	fmt.Printf("MEMORY-EVIDENCE uncapped_backlog=%d uncapped_heap_mb=%.1f capped_backlog=%d capped_heap_mb=%.1f\n",
		uncapped.backlog, uncapped.heapInuseMB, capped.backlog, capped.heapInuseMB)

	assert.Greater(t, uncapped.backlog, totalFiles/2, "without the cap the walk should have queued most of the tree")
	assert.LessOrEqual(t, capped.maxBacklog, int64(2*uploadBacklogPerThread), "the capped backlog exceeded the limit")
	assert.Less(t, capped.heapInuseMB, uncapped.heapInuseMB, "the cap should lower the heap growth of the walk")
}

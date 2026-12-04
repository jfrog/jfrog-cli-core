package transferfiles

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jfrog/gofrog/parallel"
	"github.com/jfrog/jfrog-cli-core/v2/artifactory/commands/transferfiles/api"
	"github.com/jfrog/jfrog-cli-core/v2/utils/reposnapshot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// JFMIG-158 success signal: the memory the 'jf' process holds for a full builder queue and a full uploader queue.
// Both queues hold up to tasksMaxCapacity (5M) tasks, and nothing in the product caps the uploader backlog (JFMIG-159).
// The test fills each runner (not started, so nothing is consumed) with N tasks built by the real constructors, using
// keystone-like paths of about 100 characters, and reports the retained heap per task and its extrapolation to 5M.
// Run it with -v to see the numbers.

const memoryTestTasks = 100_000

// A path like keystone's: RiotGamesApi/GHA/tests/kvm-results/<uuid>/<platform>/native/attempt-1/<name>, 101 characters.
func keystoneLikePath(i int) string {
	return fmt.Sprintf("RiotGamesApi/GHA/tests/kvm-results/%08x-0000-4000-8000-%012x/linux/native/attempt-1/t%05d", i, i, i%100000)
}

func retainedHeap() int64 {
	runtime.GC()
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return int64(stats.HeapAlloc) // #nosec G115 -- heap size is far below MaxInt64
}

// Earlier tests leave runners behind: gofrog's Run() starts a goroutine that sleeps for 10 seconds and holds on to its
// runner, whose queue can be megabytes. Freed in the middle of the measurement they would make it negative, so wait for them.
func waitForRunnerTimersToExpire(t *testing.T) {
	require.True(t, waitForCondition(30*time.Second, func() bool {
		return !strings.Contains(allGoroutines(), "parallel.(*runner).Run.func1")
	}), "gofrog timers of earlier tests are still alive")
}

func TestQueuedTasksMemoryFootprint(t *testing.T) {
	waitForRunnerTimersToExpire(t)
	require.Len(t, keystoneLikePath(1), 101)
	pcWrapper := newProducerConsumerWrapper()
	phase := &fullTransferPhase{phaseBase: phaseBase{repoKey: saturationRepoKey}}
	errorsChannelMng := createErrorsChannelMng()
	delayHelper := delayUploadHelper{delayedArtifactsChannelMng: &DelayedArtifactsChannelMng{}}

	// Builder queue: one folder task per queued folder, plus the folder's node in the repository snapshot,
	// which exists as long as the folder is not completed.
	folderRunner := parallel.NewRunner(1, memoryTestTasks, false)
	root := reposnapshot.CreateNewNode(".", nil)
	before := retainedHeap()
	for i := 0; i < memoryTestTasks; i++ {
		relativePath := keystoneLikePath(i)
		// The node's name is the folder's own name, a separate short string in the AQL result.
		require.NoError(t, root.AddChildNode(strings.Clone(relativePath[strings.LastIndex(relativePath, "/")+1:]), nil))
	}
	children, err := root.GetChildren()
	require.NoError(t, err)
	afterNodes := retainedHeap()
	for i, node := range children {
		handler := phase.createFolderFullTransferHandlerFunc(node, &pcWrapper, delayHelper, &errorsChannelMng)(folderParams{relativePath: keystoneLikePath(i)})
		_, err = folderRunner.AddTaskWithError(releaseFolderQueueReservationOnStart(&pcWrapper, handler), pcWrapper.errorsQueue.AddError)
		require.NoError(t, err)
	}
	afterFolders := retainedHeap()
	nodeBytes := float64(afterNodes-before) / memoryTestTasks
	folderTaskBytes := float64(afterFolders-afterNodes) / memoryTestTasks

	// Uploader queue: one task per file, each holding its own copy of the file's repo, path and name, as parsed from the AQL response.
	uploaderRunner := parallel.NewRunner(1, memoryTestTasks, false)
	before = retainedHeap()
	for i := 0; i < memoryTestTasks; i++ {
		file := api.FileRepresentation{
			Repo: strings.Clone(saturationRepoKey),
			Path: keystoneLikePath(i),
			Name: fmt.Sprintf("file-%07d.bin", i),
			Size: int64(i),
		}
		_, err = uploaderRunner.AddTaskWithError(transferFileHandler(&phase.phaseBase, file, &errorsChannelMng), pcWrapper.errorsQueue.AddError)
		require.NoError(t, err)
	}
	fileTaskBytes := float64(retainedHeap()-before) / memoryTestTasks
	// Keep everything alive until all the measurements are done.
	runtime.KeepAlive(children)
	runtime.KeepAlive(folderRunner)
	runtime.KeepAlive(uploaderRunner)

	const fullQueue = 5_000_000
	toGB := func(bytesPerTask float64) float64 { return bytesPerTask * fullQueue / (1 << 30) }
	t.Logf("builder queue: %.0f B per queued folder task (+ %.0f B for its snapshot node) -> 5M folders: %.2f GB (+ %.2f GB nodes)",
		folderTaskBytes, nodeBytes, toGB(folderTaskBytes), toGB(nodeBytes))
	t.Logf("uploader queue: %.0f B per queued file task -> 5M files: %.2f GB", fileTaskBytes, toGB(fileTaskBytes))
	t.Logf("fixed cost of the two 5M-slot channels: %.0f MB", float64(2*fullQueue*8)/(1<<20))
	t.Logf("both queues full: %.2f GB (+ %.2f GB nodes)", toGB(folderTaskBytes+fileTaskBytes), toGB(nodeBytes))

	// Loose sanity bounds, so the test notices an order-of-magnitude change.
	assert.Greater(t, folderTaskBytes, 100.0)
	assert.Less(t, folderTaskBytes, 1024.0)
	assert.Greater(t, fileTaskBytes, 100.0)
	assert.Less(t, fileTaskBytes, 1024.0)
}

package reposnapshot

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
)

// Convert node to wrapper and back to verify conversions.
func TestConversions(t *testing.T) {
	root := createTestSnapshotTree(t)
	node2 := getChild(root, "2")
	// Set fields to contain a non-empty value.
	node2.NodeStatus = Completed

	wrapper, err := root.convertToWrapper()
	assert.NoError(t, err)

	convertedRoot := wrapper.convertToNode()
	node2converted := getChild(convertedRoot, "2")
	assert.Equal(t, ".", node2.parent.name)
	assert.Equal(t, Completed, node2converted.NodeStatus)
}

func TestCheckCompleted(t *testing.T) {
	zero, one, two := createThreeNodesTree(t)

	// Set completed and expect false
	checkCompleted(t, false, zero, one, two)

	// Mark done exploring and zero all file counts
	markDoneExploring(t, zero, one, two)
	decrementFilesCount(t, one, two, two)

	// Run check completed one all nodes from down to top
	checkCompleted(t, true, two, one, zero)
}

func TestCalculateTransferredFilesAndSize(t *testing.T) {
	zero, one, two := createThreeNodesTree(t)

	// Run calculate and expect that the total files count and size in "zero" are zero
	totalFilesCount, totalFilesSize, err := zero.CalculateTransferredFilesAndSize()
	assert.NoError(t, err)
	assert.Zero(t, totalFilesSize)
	assert.Zero(t, totalFilesCount)

	// Mark done exploring
	markDoneExploring(t, zero, one, two)

	// Zero the files count of "two"
	decrementFilesCount(t, two, two)
	checkCompleted(t, true, two)

	// Run calculate and expect that "zero" will contain the files count and size of "two"
	totalFilesCount, totalFilesSize, err = zero.CalculateTransferredFilesAndSize()
	assert.NoError(t, err)
	assert.EqualValues(t, 1, totalFilesSize)
	assert.EqualValues(t, 2, totalFilesCount)

	// Zero the file count of "one"
	decrementFilesCount(t, one)
	checkCompleted(t, true, one, zero)

	// Run calculate and expect that "zero" will contain the files count and size of "one" and "two"
	totalFilesCount, totalFilesSize, err = zero.CalculateTransferredFilesAndSize()
	assert.NoError(t, err)
	assert.EqualValues(t, 1, totalFilesSize)
	assert.EqualValues(t, 3, totalFilesCount)
}

// Create the following tree structure 0 --> 1 -- > 2
func createThreeNodesTree(t *testing.T) (zero, one, two *Node) {
	zero = createNodeBase(t, "0", 0, nil)
	one = createNodeBase(t, "1", 1, zero)
	two = createNodeBase(t, "2", 2, one)
	addChildren(zero, one)
	addChildren(one, two)
	return
}

func checkCompleted(t *testing.T, expected bool, nodes ...*Node) {
	for _, node := range nodes {
		assert.NoError(t, node.CheckCompleted())
		actual, err := node.IsCompleted()
		assert.NoError(t, err)
		assert.Equal(t, expected, actual)
	}
}

func markDoneExploring(t *testing.T, nodes ...*Node) {
	for _, node := range nodes {
		assert.NoError(t, node.MarkDoneExploring())
	}
}

func decrementFilesCount(t *testing.T, nodes ...*Node) {
	for _, node := range nodes {
		assert.NoError(t, node.DecrementFilesCount())
	}
}

// CheckCompleted of a parent reads the status and the totals of its children, which a builder thread may be changing at the
// same time (adding the files of a folder it still explores). Run with -race: the reads must be covered by the child's lock.
func TestCheckCompletedWhileChildIsBeingFilled(t *testing.T) {
	parent := CreateNewNode("parent", nil)
	child := CreateNewNode("child", parent)
	parent.children = append(parent.children, child)
	assert.NoError(t, parent.MarkDoneExploring())

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 1000; i++ {
			assert.NoError(t, child.IncrementFilesCount(1))
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 1000; i++ {
			assert.NoError(t, parent.CheckCompleted())
		}
	}()
	wg.Wait()
}

// Restarting a node's exploration must not keep the totals loaded from the snapshot,
// because the re-scan adds every file again. Otherwise each restart inflates the totals.
func TestRestartExploringResetsTotals(t *testing.T) {
	node := CreateNewNode("dir", nil)
	for i := 0; i < 3; i++ {
		assert.NoError(t, node.IncrementFilesCount(10))
	}

	for restart := 0; restart < 3; restart++ {
		assert.NoError(t, node.RestartExploring())
		for i := 0; i < 3; i++ {
			assert.NoError(t, node.IncrementFilesCount(10))
		}
		assert.EqualValues(t, 3, node.totalFilesCount)
		assert.EqualValues(t, 30, node.totalFilesSize)
		assert.EqualValues(t, 3, node.filesCount)
	}
}

// Resume path: load a snapshot holding one completed directory and one unfinished directory with saved totals,
// re-scan the unfinished one, complete it, and expect the totals to count its files once.
func TestResumeFromSnapshotDoesNotDoubleCountTotals(t *testing.T) {
	wrapper := &NodeExportWrapper{
		Name: "root",
		Children: []*NodeExportWrapper{
			{Name: "done", Completed: true, TotalFilesCount: 5, TotalFilesSize: 50},
			{Name: "unfinished", TotalFilesCount: 3, TotalFilesSize: 30},
		},
	}
	root := wrapper.convertToNode()
	children, err := root.GetChildren()
	assert.NoError(t, err)
	assert.Len(t, children, 2)
	done, unfinished := children[0], children[1]

	// The transfer restarts exploring the unfinished directory and finds the same 3 files again.
	assert.NoError(t, unfinished.RestartExploring())
	for i := 0; i < 3; i++ {
		assert.NoError(t, unfinished.IncrementFilesCount(10))
	}
	assert.NoError(t, unfinished.MarkDoneExploring())
	for i := 0; i < 3; i++ {
		assert.NoError(t, unfinished.DecrementFilesCount())
	}
	checkCompleted(t, true, done, unfinished)

	totalFilesCount, totalFilesSize, err := root.CalculateTransferredFilesAndSize()
	assert.NoError(t, err)
	assert.EqualValues(t, 8, totalFilesCount)
	assert.EqualValues(t, 80, totalFilesSize)
}

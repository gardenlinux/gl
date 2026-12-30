package graph_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/graph"
)

func TestReverseTopologicalSort_Empty(t *testing.T) {
	t.Parallel()
	order, err := graph.ReverseTopologicalSort[int](nil, func(int) ([]int, error) { return nil, nil })
	require.NoError(t, err)
	require.Empty(t, order)
}

func TestReverseTopologicalSort_SingleNode(t *testing.T) {
	t.Parallel()
	order, err := graph.ReverseTopologicalSort([]int{1}, func(int) ([]int, error) { return nil, nil })
	require.NoError(t, err)
	require.Equal(t, []int{1}, order)
}

func TestReverseTopologicalSort_LinearChain(t *testing.T) {
	t.Parallel()
	// 1 -> 2 -> 3 -> 4
	neighbors := func(n int) ([]int, error) {
		switch n {
		case 1:
			return []int{2}, nil
		case 2:
			return []int{3}, nil
		case 3:
			return []int{4}, nil
		}

		return nil, nil
	}
	order, err := graph.ReverseTopologicalSort([]int{1}, neighbors)
	require.NoError(t, err)
	require.Equal(t, []int{4, 3, 2, 1}, order)
}

func TestReverseTopologicalSort_Diamond(t *testing.T) {
	t.Parallel()
	// 1 -> 2, 1 -> 3, 2 -> 4, 3 -> 4. Diamond.
	neighbors := func(n int) ([]int, error) {
		switch n { //nolint:revive // identical branches model the graph; collapsing them changes the test
		case 1:
			return []int{2, 3}, nil
		case 2:
			return []int{4}, nil
		case 3:
			return []int{4}, nil
		}

		return nil, nil
	}
	order, err := graph.ReverseTopologicalSort([]int{1}, neighbors)
	require.NoError(t, err)
	require.Len(t, order, 4)
	requireOrdered(t, order, 4, 2)
	requireOrdered(t, order, 4, 3)
	requireOrdered(t, order, 2, 1)
	requireOrdered(t, order, 3, 1)
}

func TestReverseTopologicalSort_DedupSharedDep(t *testing.T) {
	t.Parallel()
	// 1 -> 3, 2 -> 3. Shared dep 3 should appear only once.
	neighbors := func(n int) ([]int, error) {
		switch n { //nolint:revive // identical branches model the graph; collapsing them changes the test
		case 1:
			return []int{3}, nil
		case 2:
			return []int{3}, nil
		}

		return nil, nil
	}
	order, err := graph.ReverseTopologicalSort([]int{1, 2}, neighbors)
	require.NoError(t, err)
	require.Len(t, order, 3)
	require.Contains(t, order, 1)
	require.Contains(t, order, 2)
	require.Contains(t, order, 3)
	requireOrdered(t, order, 3, 1)
	requireOrdered(t, order, 3, 2)
}

func TestReverseTopologicalSort_MultipleRoots_Disjoint(t *testing.T) {
	t.Parallel()
	// 1 -> 2 ; 3 -> 4. Two disjoint chains.
	neighbors := func(n int) ([]int, error) {
		switch n {
		case 1:
			return []int{2}, nil
		case 3:
			return []int{4}, nil
		}

		return nil, nil
	}
	order, err := graph.ReverseTopologicalSort([]int{1, 3}, neighbors)
	require.NoError(t, err)
	require.Len(t, order, 4)
	requireOrdered(t, order, 2, 1)
	requireOrdered(t, order, 4, 3)
}

func TestReverseTopologicalSort_DuplicateRoot(t *testing.T) {
	t.Parallel()
	// Roots [1, 1] should collapse — node visited once.
	order, err := graph.ReverseTopologicalSort([]int{1, 1}, func(int) ([]int, error) { return nil, nil })
	require.NoError(t, err)
	require.Equal(t, []int{1}, order)
}

func TestReverseTopologicalSort_DuplicateNeighbors(t *testing.T) {
	t.Parallel()
	// 1's neighbor list contains 2 twice. 2 should still appear once.
	neighbors := func(n int) ([]int, error) {
		if n == 1 {
			return []int{2, 2}, nil
		}

		return nil, nil
	}
	order, err := graph.ReverseTopologicalSort([]int{1}, neighbors)
	require.NoError(t, err)
	require.Equal(t, []int{2, 1}, order)
}

func TestReverseTopologicalSort_SelfCycle(t *testing.T) {
	t.Parallel()
	neighbors := func(n int) ([]int, error) {
		if n == 1 {
			return []int{1}, nil
		}

		return nil, nil
	}
	order, err := graph.ReverseTopologicalSort([]int{1}, neighbors)
	require.Nil(t, order)
	requireCycle(t, err, []int{1})
}

func TestReverseTopologicalSort_TwoNodeCycle(t *testing.T) {
	t.Parallel()
	// 1 -> 2 -> 1
	neighbors := func(n int) ([]int, error) {
		switch n {
		case 1:
			return []int{2}, nil
		case 2:
			return []int{1}, nil
		}

		return nil, nil
	}
	order, err := graph.ReverseTopologicalSort([]int{1}, neighbors)
	require.Nil(t, order)
	requireCycle(t, err, []int{1, 2})
}

func TestReverseTopologicalSort_ThreeNodeCycle(t *testing.T) {
	t.Parallel()
	// 1 -> 2 -> 3 -> 1
	neighbors := func(n int) ([]int, error) {
		switch n {
		case 1:
			return []int{2}, nil
		case 2:
			return []int{3}, nil
		case 3:
			return []int{1}, nil
		}

		return nil, nil
	}
	order, err := graph.ReverseTopologicalSort([]int{1}, neighbors)
	require.Nil(t, order)
	requireCycle(t, err, []int{1, 2, 3})
}

func TestReverseTopologicalSort_CycleInSubgraph(t *testing.T) {
	t.Parallel()
	// 1 -> 2 -> 3 -> 2 (root is 1, cycle is 2-3, node 1 is not part of cycle).
	neighbors := func(n int) ([]int, error) {
		switch n { //nolint:revive // identical branches model the graph; collapsing them changes the test
		case 1:
			return []int{2}, nil
		case 2:
			return []int{3}, nil
		case 3:
			return []int{2}, nil
		}

		return nil, nil
	}
	order, err := graph.ReverseTopologicalSort([]int{1}, neighbors)
	require.Nil(t, order)
	requireCycle(t, err, []int{2, 3})
}

func TestReverseTopologicalSort_StringNodes(t *testing.T) {
	t.Parallel()
	// Confirm generic over comparable string type.
	neighbors := func(n string) ([]string, error) {
		switch n {
		case "a":
			return []string{"b"}, nil
		case "b":
			return []string{"c"}, nil
		}

		return nil, nil
	}
	order, err := graph.ReverseTopologicalSort([]string{"a"}, neighbors)
	require.NoError(t, err)
	require.Equal(t, []string{"c", "b", "a"}, order)
}

func TestReverseTopologicalSort_AlreadyVisitedFromOtherRoot(t *testing.T) {
	t.Parallel()
	// 1 -> 2, 3 -> 2. Visiting from root 1 marks 2 black; from root 3, 2 is skipped.
	// Order should still place 2 before both 1 and 3.
	neighbors := func(n int) ([]int, error) {
		switch n {
		case 1, 3:
			return []int{2}, nil
		}

		return nil, nil
	}
	order, err := graph.ReverseTopologicalSort([]int{1, 3}, neighbors)
	require.NoError(t, err)
	require.Len(t, order, 3)
	requireOrdered(t, order, 2, 1)
	requireOrdered(t, order, 2, 3)
}

func TestReverseTopologicalSort_NeighborsError(t *testing.T) {
	t.Parallel()
	boom := errors.New("boom")
	neighbors := func(n int) ([]int, error) {
		if n == 2 {
			return nil, boom
		}
		if n == 1 {
			return []int{2}, nil
		}

		return nil, nil
	}
	order, err := graph.ReverseTopologicalSort([]int{1}, neighbors)
	require.Nil(t, order)
	require.ErrorIs(t, err, boom)
}

func TestCycleError_Error(t *testing.T) {
	t.Parallel()
	e := &graph.CycleError[int]{
		Cycle: []int{1, 2, 3},
	}
	require.Contains(t, e.Error(), "cycle detected")
	require.Contains(t, e.Error(), "1")
	require.Contains(t, e.Error(), "2")
	require.Contains(t, e.Error(), "3")
}

func TestReachableSet_Empty(t *testing.T) {
	t.Parallel()
	order, err := graph.ReachableSet[int](nil, func(int) ([]int, error) { return nil, nil })
	require.NoError(t, err)
	require.Empty(t, order)
}

func TestReachableSet_SingleNode(t *testing.T) {
	t.Parallel()
	order, err := graph.ReachableSet([]int{1}, func(int) ([]int, error) { return nil, nil })
	require.NoError(t, err)
	require.Equal(t, []int{1}, order)
}

func TestReachableSet_LinearChain(t *testing.T) {
	t.Parallel()
	// 1 -> 2 -> 3 -> 4 — pre-order should yield 1, 2, 3, 4.
	neighbors := func(n int) ([]int, error) {
		switch n {
		case 1:
			return []int{2}, nil
		case 2:
			return []int{3}, nil
		case 3:
			return []int{4}, nil
		}

		return nil, nil
	}
	order, err := graph.ReachableSet([]int{1}, neighbors)
	require.NoError(t, err)
	require.Equal(t, []int{1, 2, 3, 4}, order)
}

func TestReachableSet_Diamond(t *testing.T) {
	t.Parallel()
	// 1 -> 2, 1 -> 3, 2 -> 4, 3 -> 4. Pre-order: roots before descendants; left before right.
	neighbors := func(n int) ([]int, error) {
		switch n { //nolint:revive // identical branches model the graph; collapsing them changes the test
		case 1:
			return []int{2, 3}, nil
		case 2:
			return []int{4}, nil
		case 3:
			return []int{4}, nil
		}

		return nil, nil
	}
	order, err := graph.ReachableSet([]int{1}, neighbors)
	require.NoError(t, err)
	require.Len(t, order, 4)
	requireOrdered(t, order, 1, 2)
	requireOrdered(t, order, 1, 3)
	requireOrdered(t, order, 2, 4)
}

func TestReachableSet_DedupSharedDep(t *testing.T) {
	t.Parallel()
	// 1 -> 3, 2 -> 3. Shared node 3 must appear only once.
	neighbors := func(n int) ([]int, error) {
		switch n { //nolint:revive // identical branches model the graph; collapsing them changes the test
		case 1:
			return []int{3}, nil
		case 2:
			return []int{3}, nil
		}

		return nil, nil
	}
	order, err := graph.ReachableSet([]int{1, 2}, neighbors)
	require.NoError(t, err)
	require.Len(t, order, 3)
	require.Contains(t, order, 1)
	require.Contains(t, order, 2)
	require.Contains(t, order, 3)
	requireOrdered(t, order, 1, 3)
}

func TestReachableSet_MultipleRoots_Disjoint(t *testing.T) {
	t.Parallel()
	// 1 -> 2 ; 3 -> 4. Roots in given order; each root pre-order'd before its descendants.
	neighbors := func(n int) ([]int, error) {
		switch n {
		case 1:
			return []int{2}, nil
		case 3:
			return []int{4}, nil
		}

		return nil, nil
	}
	order, err := graph.ReachableSet([]int{1, 3}, neighbors)
	require.NoError(t, err)
	require.Equal(t, []int{1, 2, 3, 4}, order)
}

func TestReachableSet_DuplicateRoot(t *testing.T) {
	t.Parallel()
	order, err := graph.ReachableSet([]int{1, 1}, func(int) ([]int, error) { return nil, nil })
	require.NoError(t, err)
	require.Equal(t, []int{1}, order)
}

func TestReachableSet_SelfCycle(t *testing.T) {
	t.Parallel()
	neighbors := func(n int) ([]int, error) {
		if n == 1 {
			return []int{1}, nil
		}

		return nil, nil
	}
	order, err := graph.ReachableSet([]int{1}, neighbors)
	require.NoError(t, err)
	require.Equal(t, []int{1}, order)
}

func TestReachableSet_TwoNodeCycle(t *testing.T) {
	t.Parallel()
	// 1 -> 2 -> 1
	neighbors := func(n int) ([]int, error) {
		switch n {
		case 1:
			return []int{2}, nil
		case 2:
			return []int{1}, nil
		}

		return nil, nil
	}
	order, err := graph.ReachableSet([]int{1}, neighbors)
	require.NoError(t, err)
	require.ElementsMatch(t, []int{1, 2}, order)
}

func TestReachableSet_DiamondWithBackEdge(t *testing.T) {
	t.Parallel()
	// 1 -> 2, 1 -> 3, 2 -> 4, 3 -> 4, 4 -> 1 (back-edge). Reachable set is all four.
	neighbors := func(n int) ([]int, error) {
		switch n { //nolint:revive // identical branches model the graph; collapsing them changes the test
		case 1:
			return []int{2, 3}, nil
		case 2:
			return []int{4}, nil
		case 3:
			return []int{4}, nil
		case 4:
			return []int{1}, nil
		}

		return nil, nil
	}
	order, err := graph.ReachableSet([]int{1}, neighbors)
	require.NoError(t, err)
	require.ElementsMatch(t, []int{1, 2, 3, 4}, order)
}

func TestReachableSet_NeighborsError(t *testing.T) {
	t.Parallel()
	boom := errors.New("boom")
	neighbors := func(n int) ([]int, error) {
		if n == 2 {
			return nil, boom
		}
		if n == 1 {
			return []int{2}, nil
		}

		return nil, nil
	}
	order, err := graph.ReachableSet([]int{1}, neighbors)
	require.Nil(t, order)
	require.ErrorIs(t, err, boom)
}

func TestReachableSet_StringNodes(t *testing.T) {
	t.Parallel()
	neighbors := func(n string) ([]string, error) {
		switch n {
		case "a":
			return []string{"b"}, nil
		case "b":
			return []string{"c"}, nil
		}

		return nil, nil
	}
	order, err := graph.ReachableSet([]string{"a"}, neighbors)
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b", "c"}, order)
}

func TestDFS_PreOrderMatchesReachableSet(t *testing.T) {
	t.Parallel()
	neighbors := func(n int) ([]int, error) {
		switch n {
		case 1:
			return []int{2, 3}, nil
		case 2:
			return []int{4}, nil
		}

		return nil, nil
	}
	dfsOrder, err := graph.DFS([]int{1}, neighbors, graph.PreOrder, graph.CyclesAllow)
	require.NoError(t, err)
	reachable, err := graph.ReachableSet([]int{1}, neighbors)
	require.NoError(t, err)
	require.Equal(t, reachable, dfsOrder)
}

func TestDFS_PostOrderMatchesReverseTopologicalSort(t *testing.T) {
	t.Parallel()
	neighbors := func(n int) ([]int, error) {
		switch n {
		case 1:
			return []int{2, 3}, nil
		case 2:
			return []int{4}, nil
		}

		return nil, nil
	}
	dfsOrder, err := graph.DFS([]int{1}, neighbors, graph.PostOrder, graph.CyclesError)
	require.NoError(t, err)
	topo, err := graph.ReverseTopologicalSort([]int{1}, neighbors)
	require.NoError(t, err)
	require.Equal(t, topo, dfsOrder)
}

func TestDFS_CyclesErrorStillReports(t *testing.T) {
	t.Parallel()
	// 1 -> 2 -> 1
	neighbors := func(n int) ([]int, error) {
		switch n {
		case 1:
			return []int{2}, nil
		case 2:
			return []int{1}, nil
		}

		return nil, nil
	}
	order, err := graph.DFS([]int{1}, neighbors, graph.PreOrder, graph.CyclesError)
	require.Nil(t, order)
	requireCycle(t, err, []int{1, 2})
}

func TestDFS_InvalidCyclesMode(t *testing.T) {
	t.Parallel()
	_, err := graph.DFS([]int{1}, func(int) ([]int, error) { return nil, nil }, graph.PreOrder, graph.Cycles(0))
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid cycles mode")
}

func TestDFS_InvalidOrder(t *testing.T) {
	t.Parallel()
	_, err := graph.DFS([]int{1}, func(int) ([]int, error) { return nil, nil }, graph.Order(0), graph.CyclesError)
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid order")
}

func requireOrdered[N comparable](t *testing.T, order []N, before, after N) {
	t.Helper()
	bi, ai := -1, -1
	for i, n := range order {
		if n == before && bi == -1 {
			bi = i
		}
		if n == after && ai == -1 {
			ai = i
		}
	}
	require.NotEqual(t, -1, bi, "expected %v in order %v", before, order)
	require.NotEqual(t, -1, ai, "expected %v in order %v", after, order)
	require.Less(t, bi, ai, "expected %v before %v in %v", before, after, order)
}

func requireCycle[N comparable](t *testing.T, err error, expected []N) {
	t.Helper()
	require.Error(t, err)
	cycleErr, ok := errors.AsType[*graph.CycleError[N]](err)
	require.True(t, ok, "expected *CycleError, got %T", err)
	require.ElementsMatch(t, expected, cycleErr.Cycle)
}

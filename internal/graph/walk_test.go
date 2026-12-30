package graph_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/graph"
)

type visit struct {
	node  int
	depth int
}

func TestWalkTree_PreOrder_LinearChain(t *testing.T) {
	t.Parallel()
	// 1 -> 2 -> 3
	children := func(n int) ([]int, error) {
		if n < 3 {
			return []int{n + 1}, nil
		}

		return nil, nil
	}
	var got []visit
	err := graph.WalkTree(1, children, graph.PreOrder, func(n, depth int) error {
		got = append(got, visit{
			node:  n,
			depth: depth,
		})

		return nil
	})
	require.NoError(t, err)
	require.Equal(t, []visit{
		{node: 1, depth: 0},
		{node: 2, depth: 1},
		{node: 3, depth: 2},
	}, got)
}

func TestWalkTree_PostOrder_LinearChain(t *testing.T) {
	t.Parallel()
	children := func(n int) ([]int, error) {
		if n < 3 {
			return []int{n + 1}, nil
		}

		return nil, nil
	}
	var got []visit
	err := graph.WalkTree(1, children, graph.PostOrder, func(n, depth int) error {
		got = append(got, visit{
			node:  n,
			depth: depth,
		})

		return nil
	})
	require.NoError(t, err)
	require.Equal(t, []visit{
		{node: 3, depth: 2},
		{node: 2, depth: 1},
		{node: 1, depth: 0},
	}, got)
}

func TestWalkTree_PreOrder_SiblingsLeftToRight(t *testing.T) {
	t.Parallel()
	// 1 -> {2, 3, 4}; pre-order: 1, 2, 3, 4
	children := func(n int) ([]int, error) {
		if n == 1 {
			return []int{2, 3, 4}, nil
		}

		return nil, nil
	}
	var got []int
	err := graph.WalkTree(1, children, graph.PreOrder, func(n, _ int) error {
		got = append(got, n)

		return nil
	})
	require.NoError(t, err)
	require.Equal(t, []int{1, 2, 3, 4}, got)
}

func TestWalkTree_PostOrder_SiblingsLeftToRight(t *testing.T) {
	t.Parallel()
	// 1 -> {2, 3, 4}; post-order: 2, 3, 4, 1
	children := func(n int) ([]int, error) {
		if n == 1 {
			return []int{2, 3, 4}, nil
		}

		return nil, nil
	}
	var got []int
	err := graph.WalkTree(1, children, graph.PostOrder, func(n, _ int) error {
		got = append(got, n)

		return nil
	})
	require.NoError(t, err)
	require.Equal(t, []int{2, 3, 4, 1}, got)
}

func TestWalkTree_PreOrder_DeeperTree(t *testing.T) {
	t.Parallel()
	// 1 -> {2 -> {4, 5}, 3 -> {6}}; pre-order: 1, 2, 4, 5, 3, 6
	children := func(n int) ([]int, error) {
		switch n {
		case 1:
			return []int{2, 3}, nil
		case 2:
			return []int{4, 5}, nil
		case 3:
			return []int{6}, nil
		}

		return nil, nil
	}
	var got []visit
	err := graph.WalkTree(1, children, graph.PreOrder, func(n, depth int) error {
		got = append(got, visit{
			node:  n,
			depth: depth,
		})

		return nil
	})
	require.NoError(t, err)
	require.Equal(t, []visit{
		{node: 1, depth: 0},
		{node: 2, depth: 1},
		{node: 4, depth: 2},
		{node: 5, depth: 2},
		{node: 3, depth: 1},
		{node: 6, depth: 2},
	}, got)
}

func TestWalkTree_PostOrder_DeeperTree(t *testing.T) {
	t.Parallel()
	// 1 -> {2 -> {4, 5}, 3 -> {6}}; post-order: 4, 5, 2, 6, 3, 1
	children := func(n int) ([]int, error) {
		switch n {
		case 1:
			return []int{2, 3}, nil
		case 2:
			return []int{4, 5}, nil
		case 3:
			return []int{6}, nil
		}

		return nil, nil
	}
	var got []int
	err := graph.WalkTree(1, children, graph.PostOrder, func(n, _ int) error {
		got = append(got, n)

		return nil
	})
	require.NoError(t, err)
	require.Equal(t, []int{4, 5, 2, 6, 3, 1}, got)
}

func TestWalkTree_Leaf(t *testing.T) {
	t.Parallel()
	var got []visit
	err := graph.WalkTree(42, func(int) ([]int, error) { return nil, nil }, graph.PreOrder, func(n, depth int) error {
		got = append(got, visit{
			node:  n,
			depth: depth,
		})

		return nil
	})
	require.NoError(t, err)
	require.Equal(t, []visit{{node: 42, depth: 0}}, got)
}

func TestWalkTree_ChildrenError(t *testing.T) {
	t.Parallel()
	sentinel := errors.New("boom")
	children := func(n int) ([]int, error) {
		if n == 2 {
			return nil, sentinel
		}

		return []int{n + 1}, nil
	}
	var visited []int
	err := graph.WalkTree(1, children, graph.PreOrder, func(n, _ int) error {
		visited = append(visited, n)

		return nil
	})
	require.ErrorIs(t, err, sentinel)
	// 1 was visited (PreOrder), 2 was visited (its visit happens before children
	// is called), 3 was never reached.
	require.Equal(t, []int{1, 2}, visited)
}

func TestWalkTree_ChildrenErrorPostOrder(t *testing.T) {
	t.Parallel()
	sentinel := errors.New("boom")
	children := func(n int) ([]int, error) {
		if n == 1 {
			return nil, sentinel
		}

		return nil, nil
	}
	var visited []int
	err := graph.WalkTree(1, children, graph.PostOrder, func(n, _ int) error {
		visited = append(visited, n)

		return nil
	})
	require.ErrorIs(t, err, sentinel)
	// PostOrder: visit fires after children; children() at root errored, so the
	// visitor never runs.
	require.Empty(t, visited)
}

func TestWalkTree_VisitErrorPreOrder(t *testing.T) {
	t.Parallel()
	sentinel := errors.New("stop")
	children := func(n int) ([]int, error) {
		return []int{n + 1}, nil
	}
	var visited []int
	err := graph.WalkTree(1, children, graph.PreOrder, func(n, _ int) error {
		visited = append(visited, n)
		if n == 2 {
			return sentinel
		}

		return nil
	})
	require.ErrorIs(t, err, sentinel)
	// 1 then 2 visited; 2 errored before children(2) was called, so 3 unreached.
	require.Equal(t, []int{1, 2}, visited)
}

func TestWalkTree_VisitErrorPostOrder(t *testing.T) {
	t.Parallel()
	sentinel := errors.New("stop")
	// 1 -> 2 -> 3 (3 is leaf). PostOrder visits 3 first; have it error.
	children := func(n int) ([]int, error) {
		if n < 3 {
			return []int{n + 1}, nil
		}

		return nil, nil
	}
	var visited []int
	err := graph.WalkTree(1, children, graph.PostOrder, func(n, _ int) error {
		visited = append(visited, n)
		if n == 3 {
			return sentinel
		}

		return nil
	})
	require.ErrorIs(t, err, sentinel)
	require.Equal(t, []int{3}, visited)
}

func TestWalkTree_UnknownOrder(t *testing.T) {
	t.Parallel()
	err := graph.WalkTree(
		1,
		func(int) ([]int, error) { return nil, nil },
		graph.Order(99),
		func(int, int) error { return nil },
	)
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid order")
}

func TestWalkTree_StringNodes(t *testing.T) {
	t.Parallel()
	// Sanity: any (not just int).
	children := func(s string) ([]string, error) {
		if s == "root" {
			return []string{"a", "b"}, nil
		}

		return nil, nil
	}
	var got []string
	err := graph.WalkTree("root", children, graph.PreOrder, func(s string, _ int) error {
		got = append(got, s)

		return nil
	})
	require.NoError(t, err)
	require.Equal(t, []string{"root", "a", "b"}, got)
}

package module_test

// This file documents coverage exclusions for package module: lines that go test -cover
// reports as uncovered but that are either provably unreachable or deliberately out of scope.
// It exists so a future session knows these gaps are intentional, not oversights. No tests here.
//
// Verified independently (adversarial read of internal/graph/dfs.go and the call sites).
//
// PROVABLY IMPOSSIBLE (cannot be covered by any input):
//
//   start.go  error return from selectConfigurables's graph.ReachableSet
//   start.go  error return in start() that only relays the above
//   module.go error return from buildDeps's graph.ReachableSet
//   module.go the Init wrap of buildDeps's error (buildDeps' only error source is that ReachableSet)
//     Why: ReachableSet = DFS(PreOrder, CyclesAllow). DFS errors only on an invalid order/cycles
//     mode (both fixed valid here) or when its edge callback returns non-nil. Every callback at
//     these sites returns a literal nil, and CyclesAllow suppresses cycle errors, so no error path.
//
//   module.go error from mapstructure.NewDecoder in ParseConfig
//     Why: NewDecoder errors only when Result is non-pointer or a nil pointer. All callers pass a
//     non-nil &cfg. (Note: the *T type alone does NOT guarantee this — a nil typed pointer would
//     trigger it — so this is held dead by caller discipline, not the signature.)

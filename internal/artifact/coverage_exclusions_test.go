package artifact_test

// Coverage exclusions for package artifact: uncovered lines that are provably unreachable.
// Exists so future sessions know these gaps are intentional. No tests here. Verified independently.
//
// PROVABLY IMPOSSIBLE:
//
//   engine.go  cbor EncMode / DecMode error returns in NewEngine
//     Why: the options are fixed valid literals (SortCoreDeterministic is in range; all other
//     fields are zero-value defaults, each valid). EncMode/DecMode cannot error on them.
//
//   engine.go  registry.origin error inside buildOrGet's build branch
//     Why: the registry map is written only by registerOrigin inside NewEngine and never mutated
//     after. buildGraph resolves origin(key) for every key and aborts on failure, so only keys with
//     a successful lookup reach g.keys, over which run() dispatches buildOrGet. The re-lookup of an
//     already-admitted key against the immutable registry cannot newly fail.
//
//   graph.go  error return from the prerequisites graph.ReachableSet
//     Why: its edge callback returns a literal nil and ReachableSet uses CyclesAllow, so it cannot
//     error. (The other ReachableSet in buildGraph CAN error via its callback — that is a different,
//     covered branch.)

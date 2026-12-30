package gl_test

// Coverage exclusions for package gl. No tests here. Verified independently.
//
// PROVABLY IMPOSSIBLE:
//
//   gl.go  NewEngine error return inside GL.Configure
//     Why: GL constructs the engine with exactly one origin (the builder). registerOrigin cannot
//     conflict with a single origin, its prefixes "pkg:"/"deb:" are valid and non-conflicting, and
//     CBOR Enc/DecMode cannot fail on fixed options. NewEngine cannot error here.
//
// AGREED OUT OF SCOPE (reachable in principle, no clean unit path):
//
//   gl.go  the `return nil` success arm of BuildOne's build closure
//     Reachable only by a successful engine.BuildOne, which needs either a real package build
//     (integration, not a unit test) or a fake CAS returning a cache hit. The hit path requires the
//     fake to return a valid manifest blob, and the manifest wire struct is unexported — hand-
//     encoding its CBOR would couple the test to the wire format (brittle). Deliberately left
//     uncovered rather than ship a fragile test. This is pre-existing glue, not BOS-introduced.

package builder_test

// Coverage exclusions for package builder. No tests here. Verified independently.
//
// PROVABLY IMPOSSIBLE:
//
//   builder.go  regexp.Compile error returns for the two orig-tar regex literals
//   builder.go  debian.NewChangelogGrammar error return
//     Why: all are hardcoded valid RE2 patterns; regexp.Compile cannot error on them, and
//     NewChangelogGrammar only errors if its two hardcoded regexes fail to compile.
//
//   builder.go  error wrap of b.sourceArches in loadPackages
//     Why: sourceArches is `return candidates, nil` — it never returns a non-nil error, and it is a
//     concrete method (no interface override), so the wrap cannot fire.
//
//   builder.go  error return of concurrency.NewTaskRunner in loadPackages
//     Why: it only fails for an invalid failure mode, and the mode is a valid constant here.
//
// AGREED OUT OF SCOPE (reachable only under an environmental/syscall fault, no injection seam):
//
//   builder.go  filepath.Abs error returns (packages / temp_dir)
//     Reachable only if the path is relative AND os.Getwd fails (cwd deleted/unreadable) — an
//     environmental fault, never a config input. CLAUDE.md "syscall that doesn't fail in practice".
//
//   builder.go  builderProducer.Start rollback + StartLocal / Spawn error returns;
//   builder.go  builderProducer.Stop env-stop error appends
//     Reachable only on fork/namespace syscall failures. Covering them would require a prod seam to
//     inject a failing execenv (execenv.StartLocal is a direct package call) — rejected to avoid
//     modifying prod for tests. CLAUDE.md "syscall failures / privileges the test env can't provide".
//
// NOT BOS, INTEGRATION-ONLY (separate from the split this task covered):
//
//   debianpackagebuild.go  the Build machinery (resolveBuildDeps/buildRootfs/extractSource/
//     buildBinaryPackages/storeBinaryPackages and their helpers that shell out via cmd.Exec)
//     Runs real dpkg/tar/dpkg-buildpackage inside a pivoted container against a populated rootfs of
//     real .debs. Not hermetic or fast; exercised by the full build validation, not by ./test. Pure
//     helpers here (index parsing, profile reading, hashing) remain fair unit-test targets.
//
// ROOTFS, NOT AGREED YET:
//
//   rootfs.go  every uncovered line returns a wrapped error. TestRootfs_Build runs everything else for real, with small packages and with
//     the dpkg, sh, and tar of this machine.
//     - ReachableSet in newRootfs, findCandidates, and findUnlisted only returns errors of its callbacks, and these have none.
//     - NewResolver only fails for an arch that cannot be parsed, and the closure of the essential packages is part of a closed set.
//     - The rest needs a mount, a spawn, a command, or a file operation that fails in the middle of the assembly.

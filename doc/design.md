# GL

## Architecture and Design

gl is a build system for Garden Linux. It builds all Debian packages of a system from source, each one in its own container, and assembles them into a complete root filesystem. The results are reproducible, and every installed program can be traced back to its source.

Instead of many package repositories and binary snapshots, there's one Git repository with the definitions of all packages and systems, and one dependency-driven pipeline that builds them. A commit describes a complete system. gl builds only what a target needs, and reuses every result that it already has.

```mermaid
flowchart LR
    P["Package definitions"] --> G["Artifact graph"]
    S["System definitions"] --> G
    G --> B["Package builds<br/>in containers"]
    I["Source archives<br/>and build tools"] --> B
    G --> A["System assembly"]
    B -->|"Debian packages"| A
    A --> R["Root filesystem"]
    A --> L["Package inventory"]
```

## Components

| Component | What It Does |
|---|---|
| Engine | Finds out what has to be built, and builds it in parallel |
| Builder | Builds Debian packages and assembles root filesystems |
| Store | Keeps all downloaded inputs and all results, addressed by their content |
| Execution environments | Give every build its own container |
| Maintenance commands | Get new versions from Debian, merge them with local changes, and pin all inputs |
| Module framework | Configures and connects the components, and starts them when they're needed |

## The Artifact Graph

The engine knows nothing about packages, Debian or Linux. It only knows artifacts. An artifact has a name, depends on other artifacts, and knows how to build itself. The builder adds three kinds of them:

- `pkg:zlib:arm64` is the build of the source package `zlib`.
- `deb:zlib1g:arm64` is one of the binary packages from this build.
- `rootfs:base:arm64` is the root filesystem `base`, with an inventory of its packages.

Their dependencies form a graph that drives the whole build. gl follows it from the target to everything that the target needs, and builds nothing else. That keeps every build minimal.

gl supports several architectures at once. The architecture is part of every name, and a single graph can contain packages for amd64 and arm64 side by side.

### Input Hashes and Caching

Before anything is built, gl calculates an input hash for every artifact in the graph. For a package, it covers the architecture and the complete definition, with the packaging, all patches, the build options, and the hashes of all pinned inputs down to the compiler. It also covers the input hashes of the packages that this one is built on.

If the store has a result for an input hash, gl reuses it. Otherwise, gl builds the artifact. A change to a package gives new input hashes to the package and to everything that's built on it, and all other results stay valid. For example, these are the packages in `base` that gl rebuilds after a change to `zlib`. Each arrow is a binary package that one build gets from another:

```mermaid
flowchart LR
    Z["zlib"] -->|"zlib1g-dev"| D["dpkg"]
    Z -->|"zlib1g-dev"| O["openssl"]
    O -->|"libssl-dev"| C["coreutils"]
    O -->|"libssl-dev"| K["kmod"]
```

`coreutils` doesn't use `zlib` itself. The change reaches it through `openssl`. Other changes reach fewer packages, or more:

| Change | What gl Builds for `base` |
|---|---|
| None | Nothing |
| The list of packages in `base` | The root filesystem, and packages that are new |
| A program such as `sed` | This package and the root filesystem |
| A library such as `zlib` | Five packages and the root filesystem |
| The C library | Nearly all packages and the root filesystem |

### Packages That Need Each Other

Some Debian packages need each other. `libssl3t64` depends on `openssl-provider-legacy`, and the other way around. With only one kind of edge, the graph would have a circle here, and neither of the two could ever be finished.

That's why there are two kinds. A dependency says what has to be finished before a build starts. An inclusion says what comes along. Whoever depends on `libssl3t64` also gets `openssl-provider-legacy`, but neither of the two waits for the other. gl adds the inclusions by itself, between all packages from the same source, so they always come from the same build.

### Other Kinds of Artifacts

An artifact can be anything that has inputs and is worth doing only once, such as a disk image, a signature or a test run. A test run doesn't even need a result. The store just remembers that it has passed for exactly these inputs.

A new kind of artifact only brings its inputs, its dependencies and its build steps. The graph, the caching and the parallel execution come from the engine. That makes the engine a long-term foundation for everything that Garden Linux builds, not only for packages.

## The Content-Addressable Store

All downloaded inputs and all results are blobs in the store. The address of a blob is the hash of its content. The same content is stored only once, no matter how many packages, branches or releases use it, and a blob never changes, because different content has a different address.

For every finished build, the store has a manifest, which lists the results with their names and hashes, and a reference from the input hash to this manifest. When the same input hash comes up again, gl reads the manifest and passes the hashes on to whoever needs them. It can reuse a complete system without opening a single package.

The store is a pluggable module behind a small interface, and the configuration selects the implementation. Blobs are streamed through this interface, so the rest of gl doesn't have to know where they are. An object store or an OCI registry fits there just as well. Then a whole team and its CI can share every result, because it doesn't matter which machine has built it.

## Package Builds

gl builds packages from Debian's own packaging, and nine out of ten definitions use it without changing a single line. So Garden Linux gets Debian's experience, its updates and its security fixes, and keeps control over everything that goes into a build.

A definition contains the packaging, all patches and the build options, and pins all other inputs by their hashes. The build tools, such as the compiler, are pinned binary packages from Debian, and none of them gets into a finished system. A definition also names the packages from gl that it builds on, for example libraries. gl builds those first, and they take the place of Debian's.

gl has its own resolver for Debian's dependencies. It handles versions, alternatives, virtual packages, conflicts, build profiles and architectures. If a choice leads to a conflict, it goes back and tries another one. If nothing works, it shows the chain of dependencies that leads to the problem. It selects the tools for a build from tens of thousands of packages within seconds.

### Isolation

Every package is built in its own container, and gl itself is the container runtime. It's a single program that needs no root privileges, no daemon and no other container software, and it also works inside of another container.

A container has its own root filesystem, processes, mounts, users, devices and temporary directories. It contains only the packages that the build needs, and inherits neither environment variables nor the umask from outside. Paths, users and locale are always the same, which makes builds deterministic. The build itself runs as an unprivileged user.

gl starts a copy of itself in every container. This copy runs the commands, takes care of the processes that they leave behind, and ends everything if a build fails or is interrupted. To the rest of gl, a container looks like the local machine, with the same interface for commands, pipelines, atomic edits, mounts and further containers inside. The tests run the same commands locally and in namespaces, and expect the same results and the same errors.

## Reproducibility

The same definition gives the same result, bit by bit. That goes for packages and for root filesystems. Builds run under fixed conditions, and time stamps come from the changelogs of the packages and not from the clock.

All packages have been built from scratch on different virtual machines, with identical results. The only exception is the kernel, because Debian's packaging signs its modules with a new random key in every build.

The results are also stable over time. Within a few months, thousands of lines of gl have changed, and it has moved to a new version of Go, but all packages with an unchanged definition still have the same hashes. That's also how larger changes to gl are tested. All packages are built again, and their hashes have to stay the same.

## Root Filesystems

A system definition is a list of packages. gl adds everything that they need at run time, and can only choose from packages that it has built from source. Nothing else gets into a system. `min`, for example, is bash, coreutils, dpkg and what they need, less than 100 MB unpacked. `base` adds the kernel, kmod, grep, sed, diffutils, findutils and hostname, and takes less than 200 MB.

The difficult part is the installation. Debian's packages bring installation scripts, and these rely on the usual tools of a Debian system. The script of the C library, for example, compares versions with `sed` and can ask questions through debconf, which needs Perl. The finished system often has no use for any of these tools.

That's why gl keeps these tools apart from the system. For the installation, it places them underneath the system with an overlay. `dpkg` and the scripts find a complete Debian system with all tools, and everything that they write goes into the system itself. Then gl takes the tools away again. What remains is a normal Debian runtime environment, with the accounts, the package database and everything else that the scripts have set up.

This makes APT, Perl and debconf optional. gl doesn't use APT at all, because it has its own resolver, and the other two only have to be there during the installation. Even packages that Debian marks as essential are optional. The mark means that other packages can rely on them, above all during their installation. If a system is always replaced as a whole, nothing gets installed later, and it only has to contain what it uses itself.

Everything is where Debian puts it. There's no store inside of the system, and no program had to be changed to find its libraries. In `base`, all programs and libraries have the same rpaths as in Debian's own packages.

## Traceability and Supply Chain

gl adds a hash of the source to the version of every package, and creates an inventory of every root filesystem. This is an entry from the inventory of `base`, shortened:

```text
Package: sed
Version: 4.9-3+gl~5c01e06c
SHA256: e663098214f33a0463c07c34c1b5b2fed6b20b858572d2454923b0432c46c341
```

Three steps lead from an installed program back to its source:

1. `dpkg -S /usr/bin/sed` shows that the program belongs to the package `sed`, and `dpkg -s sed` shows its version.
2. The inventory has the hash of exactly this package, which is also its address in the store.
3. `5c01e06c` is the beginning of the source hash, which covers the source archive, the packaging and all patches. It leads to the definition in Git, with the hash and the URL of every download, including the build tools.

The supply chain starts at Debian's signature. When gl imports a package or pins build tools, it verifies the signature of Debian's archive metadata, and for the current archive also that the metadata hasn't expired. The metadata leads to the hashes of all packages, and every download has to match its hash.

## Package Updates, Patches and Release Branches

All definitions are in Git, so developers maintain packages with a normal Git workflow:

- **Package updates:** `gl pkg import` brings a package to Debian's newest version and keeps all local changes. It does a three-way merge of Debian's old packaging, Debian's new packaging and the definition, and reports a conflict where both sides have changed the same lines. If the build dependencies have changed, `gl pkg lock` pins the tools again.
- **Patches:** A patch is a commit like any other, with a review and a history. Later imports keep it.
- **Release branches:** A release is a branch with its own versions, patches and settings. It can get a single fix without a new version of the package. All branches share the store, so a release only builds what's different there.

[Maintaining Packages](maintaining_packages.md) describes each of these steps.

## Modules and Configuration

The components of gl live in a module framework. A module declares its settings, the other modules that it needs, and what to do when it starts and stops. The framework turns that into one configuration, and connects the modules with each other. An implementation registers itself under a name, and the configuration selects it by that name. Before anything starts, the framework checks that all references are valid and that there's no circle.

Every part of the configuration can be overridden with an environment variable, which makes gl easy to deploy. The name follows the structure of the configuration, so `builder.temp_dir` in `gl.yaml` becomes `GL_BUILDER_TEMP_DIR`. A container or a CI job can even configure gl through its environment alone, without a configuration file.

Modules can start on demand, after the ones that they depend on, and they stop in the reverse order. The container runtime, for example, only starts when there's something to build. If the store already has everything, gl checks hundreds of artifacts in about a second, and the container runtime never starts.

## Parallel Execution

Independent tasks run in parallel. The same scheduler loads the definitions, starts the modules, downloads the inputs and builds the packages, each task as soon as everything that it depends on is finished. If a build fails, gl skips what depends on it and finishes everything else, so the next run can continue from there.

With `--glacial`, gl does all of its work in a single goroutine, as far as that's possible. That way, a complete run can be traced with a debugger.

## Tests

Thousands of tests cover over 90% of the code, including the code that runs inside of the containers. They run in random order and with a race detector.

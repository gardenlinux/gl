# Maintaining Packages

gl builds Debian packages from the definitions in `pkgs/`, and root filesystems from the definitions in `rootfs/`. This page is for everybody who changes these definitions. You should know Debian packages and git.

## Build from a Fresh Clone

Run all commands in the root of the clone.

```sh
go build -o ~/.local/bin/gl ./cmd
gl pkg fetch
export GL_BUILDER_TEMP_DIR=/var/tmp
gl build rootfs:base:arm64
```

`~/.local/bin` stands for any directory in your `PATH`.

- `gl pkg fetch` downloads the source archives and build tools of all packages into `cas/`, and checks their hashes. That's 1.5 GB. Run it again after a `git pull` or `git switch`, it only downloads what's missing.
- `gl build` builds everything that `rootfs/base.yml` needs. The first time takes about an hour, after that gl only builds what has changed.
- When gl has assembled a root filesystem, it logs the hashes of the archive and of the list of its packages. All results are in `cas/blob/`. A file with the hash `abcdef...` is `cas/blob/ab/cdef...` there.
- gl needs up to 10 GB for a build. By default it builds in `/tmp`, which is often in memory. So always set `GL_BUILDER_TEMP_DIR`.
- `gcc-16` and `glibc` at the same time can need more than 8 GB of memory. If you have less than 16 GB, build them one after the other with `GL_BUILDER_PARALLEL=2 gl build pkg:glibc:arm64`, and then the rest.

## What a Definition Consists Of

Each source package has a directory in `pkgs/`:

| File | Content | Written by |
|---|---|---|
| `src/` | Debian's `debian/` directory, or the whole source of a native package, with our changes | `gl pkg import` and you |
| `sources.yml` | hashes and URLs of the source archives and of Debian's original packaging | `gl pkg import` |
| `build.yml` | build profiles and options, and `depends` | you |
| `build_tools.yml` | every package that gets installed for the build, with version, hash and URLs | `gl pkg lock` |
| `build_deps.yml` | hash of the index of these packages | `gl pkg lock` |

`depends` names the packages that gl builds itself and that this one is built against, for example `zlib:zlib1g-dev`. gl builds a package again when a file in its directory changes, or when a package in its `depends` changes.

The version of a package is Debian's version plus `+gl~` and a hash of its source, for example `1.35+dfsg-4+gl~f96fe4f2`. So each change gives a new version, and you don't need to add an entry to the changelog.

`gl.yaml` has the settings: the suite that new versions come from, and the snapshot of Debian that all build tools come from.

## Update a Package

```sh
gl pkg import zlib
```

This gets the newest version from Debian and merges it with our changes. If gl says that the build dependencies have changed, pin the tools again:

```sh
gl pkg lock zlib
```

Then look at the changes, build, and commit:

```sh
git add --all --force pkgs/zlib
git diff --cached
gl build rootfs:base:arm64
git commit -m "Update zlib"
```

- Always use `--force`. Some packages contain a `.gitignore`, and without it, git leaves out files that the build needs.
- `gl build` shows a line with `Building artifact=pkg:` for each package that it builds, here `zlib`, `openssl`, `coreutils`, `dpkg` and `kmod`. All others are reused.
- `gl pkg import --version <version> <name>` gets another version than the newest one. If Debian doesn't have it any more, add `--suite sid --snapshot <time>`. The page of the package on [snapshot.debian.org](https://snapshot.debian.org) says when a version was there.

## Patch a Package

Do this if you need a fix, but the version has to stay. Put the patch into `src/debian/patches`, and its name at the end of `series`:

```sh
patch=0001-tar-make-GNUSparseFile-headers-reproducible.patch
curl -fL -o pkgs/tar/src/debian/patches/$patch https://sources.debian.org/data/main/t/tar/1.35+dfsg-7/debian/patches/$patch
echo $patch >> pkgs/tar/src/debian/patches/series
gl build pkg:tar:arm64
git add --all --force pkgs/tar
git commit -m "Patch tar"
```

If `src/debian/source/format` says `3.0 (native)`, the package has no patches. Change its files directly.

The next `gl pkg import` keeps your patch. If Debian has it by then under the same name, it's there only once. If Debian has it under another name, the build fails because the patch is already applied. Then remove yours.

## Maintain a Release Branch

A release branch is a normal git branch, `git switch --create release` starts one. It has its own versions, patches and settings. All branches share `cas/`, so nothing is built twice. The commands on it are the same.

Often a release should get a fix, but not the new version. If `main` already has the fix, take only the patch from there:

```sh
git switch release
patch=Fix-buffer-overflow-bug-in-non-blocking-gzwrite.patch
git restore --source main pkgs/zlib/src/debian/patches/$patch
echo $patch >> pkgs/zlib/src/debian/patches/series
gl build rootfs:base:arm64
git add --all --force pkgs/zlib
git commit -m "Fix zlib"
```

The build tools of a branch should all come from the same time, except those of the kernel, which has its own. After a change of `snapshot` in `gl.yaml`, `gl pkg lock --rootfs $(ls pkgs | grep -vx linux)` pins them all again. Tools that need a newer glibc than the one in `pkgs/glibc` don't work, so update glibc first.

## Resolve a Conflict

If Debian and we have changed the same lines, `gl pkg import` ends with an error like this:

```
cannot import packages: package "zlib": conflicts to resolve: debian/control (has conflict markers)
```

Everything else is already written. Open the files that it lists, they are in `pkgs/zlib/src`. Decide what to do with the lines between `<<<<<<< ours` and `>>>>>>> Debian`, and remove the markers. This finds the ones that are left:

```sh
grep -rn -e '^<<<<<<< ' -e '^>>>>>>> ' pkgs/zlib/src
```

Then continue as after any other update. Or go back to the last commit:

```sh
git restore --staged --worktree pkgs/zlib
git clean -d --force -x pkgs/zlib
```

## Add a New Package

```sh
gl pkg import less
```

This creates the definition, except for the build tools. Now go through `Build-Depends` in `src/debian/control`. This shows if gl builds such a package itself, here in `pkgs/ncurses`:

```sh
grep -l '^Package: libncurses-dev$' pkgs/*/src/debian/control
```

Add each of them to `depends` in `build.yml`. A program written in C always needs `glibc:libc6-dev` as well. For `less`, it's this line:

```yaml
depends: [glibc:libc6-dev, ncurses:libncurses-dev]
```

Then pin the tools, build, and commit:

```sh
gl pkg lock less
gl build pkg:less:arm64
git add --all --force pkgs/less
git commit -m "Add less"
```

To install it, add `less:less` to a file in `rootfs/`. The first name is the source package, the second one the binary package.

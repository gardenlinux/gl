# Example of a Release Branch

This branch shows how a release gets a security fix, but not the new version of the package. It isn't a real release. It starts at the end of `workflow`, and the fix is the commit "Fix zlib". How release branches work is explained in [Maintaining Packages](maintaining_packages.md).

On the branch `examples`, zlib was updated to the version of Debian that has the fix. Here, zlib stays at 1:1.3.dfsg+really1.3.2-3 and only gets the patch from there:

```sh
patch=Fix-buffer-overflow-bug-in-non-blocking-gzwrite.patch
git restore --source examples pkgs/zlib/src/debian/patches/$patch
echo $patch >> pkgs/zlib/src/debian/patches/series
gl build rootfs:base:arm64
git add --all --force pkgs/zlib
git commit -m "Fix zlib"
```

- `gl build` builds the same 5 of the 32 packages as after the update: `zlib`, `openssl`, `dpkg`, `coreutils` and `kmod`. That takes about 5 minutes on 4 cores.
- The version of the package changes from `1:1.3.dfsg+really1.3.2-3+gl~d8fb3d18` to `1:1.3.dfsg+really1.3.2-3+gl~b8d99f0f`. The part in front of `+gl~` is still Debian's version, and the part behind it is the hash of our source.
- All branches share the results in `cas/`. After a switch back to `workflow` or `examples`, gl builds nothing.

`doc/examples.md` on the branch `examples` has a small program that shows if zlib still has the bug. With the zlib from this branch, it prints `b'................'`, so the bug is gone.

# Examples

This branch shows two real changes that were made with the commands from [Maintaining Packages](maintaining_packages.md). Each of them is one commit on top of `workflow`, "Update zlib" and "Patch tar".

A third example, a fix on a release branch, is on the branch `examples_release`.

To repeat an example, start a new branch at `workflow` and run its commands. The times are from an arm64 machine with 4 cores that had already built everything on `workflow`.

## Update zlib

zlib 1:1.3.dfsg+really1.3.2-3 has a security bug, CVE-2026-85091. If a program writes to a non-blocking pipe with `gzwrite` and the pipe can't take all of the data, the next `gzwrite` can write behind the end of the program's buffer. Debian has fixed this in the next version, so we update:

```sh
gl pkg import zlib
gl pkg lock zlib
git add --all --force pkgs/zlib
gl build rootfs:base:arm64
git commit -m "Update zlib"
```

- `gl pkg import` gets Debian's new packaging, which contains two new patches. The source archive stays the same. gl also says that the build dependencies have changed. If Debian has an even newer version by now, `gl pkg import --snapshot 20261230T000000Z zlib` still gets this one.
- `gl pkg lock` selects the same tools as before, because Debian has only changed the dependencies for cross builds. So the commit doesn't change `build_tools.yml`.
- `gl build` builds 5 of the 32 packages: `zlib`, then `openssl` and `dpkg`, which are built against `zlib`, then `coreutils` and `kmod`, which are built against `openssl`. It reuses the other 27, including the kernel and the compiler. That takes about 5 minutes, while a build of everything takes about an hour.

This shows that the bug is gone. The first two lines unpack the new root filesystem. gl prints the hash of its archive in the line `Stored rootfs`, and `cas/blob/ab/cdef...` is the archive with the hash `abcdef...`.

```sh
mkdir /var/tmp/base
tar -xf cas/blob/ab/cdef... -C /var/tmp/base
cd /var/tmp/base
python3 - <<'EOF'
import ctypes, os

libz = ctypes.CDLL("./usr/lib/aarch64-linux-gnu/libz.so.1")
libz.gzdopen.restype = ctypes.c_void_p
libz.gzwrite.argtypes = [ctypes.c_void_p, ctypes.c_char_p, ctypes.c_uint]

pipe = os.pipe2(os.O_NONBLOCK)[1]
gz = libz.gzdopen(pipe, b"wbT")
data = ctypes.create_string_buffer(b"a" * 100000 + b"." * 16)
libz.gzwrite(gz, b"x", 1)
libz.gzwrite(gz, data, 100000)
libz.gzwrite(gz, b"OVERFLOW", 8)
print(data.raw[100000:100016])
EOF
```

It prints the 16 bytes behind the data, which zlib must not change. With the old zlib that's `b'OVERFLOW........'`, with the new one `b'................'`.

## Patch tar

In the POSIX format, `tar` writes its process ID into archives of sparse files, so two archives of the same file are different every time. Debian has a patch for this in 1.35+dfsg-7. We stay on 1.35+dfsg-4 and only take the patch:

```sh
patch=0001-tar-make-GNUSparseFile-headers-reproducible.patch
curl -fL -o pkgs/tar/src/debian/patches/$patch https://sources.debian.org/data/main/t/tar/1.35+dfsg-7/debian/patches/$patch
echo $patch >> pkgs/tar/src/debian/patches/series
gl build rootfs:base:arm64
git add --all --force pkgs/tar
git commit -m "Patch tar"
```

- gl only builds `tar`, because no other package is built against it, and then the root filesystem. Together that takes about a minute.
- The version of the package changes from `1.35+dfsg-4+gl~f96fe4f2` to `1.35+dfsg-4+gl~e29dc000`. The part in front of `+gl~` is still Debian's version, and the part behind it is the hash of our source.

This shows the difference, again in the unpacked root filesystem. The first program in the last line makes `tar` use the libraries from there:

```sh
truncate -s 1M /var/tmp/sparse
echo data >> /var/tmp/sparse
usr/lib/ld-linux-aarch64.so.1 --library-path usr/lib/aarch64-linux-gnu usr/bin/tar --format=posix --sparse -C /var/tmp -cf - sparse | grep -ao 'GNUSparseFile\.[0-9]*'
```

The old `tar` prints another number each time, the new one always prints `GNUSparseFile.0`.

# Platform Support

Gecko is a single static binary with no runtime dependencies. On Linux it does
not link against the C library, so one binary runs on every distribution,
glibc or musl.

## Supported platforms

"Tested" means CI runs it on every pull request, natively or in the
distribution's own container image, with an end-to-end run (`hatch`, secrets,
`check`, `crawl`, `grip`, an update, `fmt`, `molt`). Native runs also execute
the unit tests. "Supported" without "tested" means the same binary is expected
to work there and problems are treated as bugs, but CI has no runner for it.

### Windows

| Version | amd64 | arm64 |
|---|---|---|
| Windows 11 | supported | tested |
| Windows Server 2025 | tested | supported |
| Windows Server 2022 | tested | n/a |
| Windows 10, Windows Server 2016 and 2019 | supported | supported (Windows 10 only) |
| The next Windows Server release | to be added to CI when a preview image is available | |

The floor is set by the Go toolchain: Windows 10 / Windows Server 2016.
Gecko runs under Windows PowerShell 5.1, PowerShell 7, `cmd.exe` and Windows
Terminal. CI drives it from both PowerShells.

On Windows, Gecko:

- restricts state, lock, plan and secrets files to the current user and SYSTEM
  with an explicit access list (Unix-style mode bits mean nothing on NTFS);
- switches the console to UTF-8 and enables color processing, and prints
  without color when the console cannot do that or output is redirected;
- accepts drive-letter and UNC paths and CRLF line endings in `.scute` and
  `.snack` files;
- hides the secrets passphrase while it is typed.

### Linux

amd64 and arm64. Each image below is tested on amd64, and arm64 is tested on
Ubuntu. The packages are installed and removed with each family's package
manager in CI.

| Distribution | Tested images | Package |
|---|---|---|
| Ubuntu LTS | 22.04, 24.04 | `.deb` |
| Debian | stable, oldstable | `.deb` |
| RHEL family | Rocky Linux 8 and 9, AlmaLinux 9 | `.rpm` |
| Fedora | latest | `.rpm` |
| SUSE | openSUSE Leap 15 (SLES 15 uses the same package) | `.rpm` |
| Alpine (musl) | latest | `.apk` |
| Arch | latest | `.pkg.tar.zst` |

The floor is Linux kernel 3.2.

### macOS

amd64 and arm64; arm64 is tested.

## Not built today

32-bit systems and other architectures (armv7, riscv64, ppc64le, s390x) are
not built. Gecko has no architecture-specific code, so `go build` from source
works on any target Go supports.

## Raising the Go version

The supported floor comes from the Go release Gecko is built with. A change
that raises the Go version must check Go's minimum requirements first; it may
not drop a platform listed here without a deliberate decision.

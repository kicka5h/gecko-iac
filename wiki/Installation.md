# Installation

## Homebrew (macOS / Linux) — recommended

```bash
brew install gecko-iac/gecko/gecko
```

> Once the formula lands in homebrew-core, `brew install gecko` will work directly.

## curl (macOS / Linux)

```bash
curl -fsSL https://raw.githubusercontent.com/kicka5h/gecko-iac/main/scripts/install.sh | sh
```

The script detects your OS and architecture, downloads the correct binary from the latest GitHub release, verifies the SHA256 checksum, and installs it to `/usr/local/bin/gecko`.

## Windows (PowerShell)

```powershell
irm https://raw.githubusercontent.com/kicka5h/gecko-iac/main/scripts/install.ps1 | iex
```

Installs to `$env:LOCALAPPDATA\gecko\gecko.exe` and adds it to your `PATH`.

## Go install

```bash
go install github.com/gecko-iac/gecko@latest
```

Requires Go 1.22+.

## Linux packages

Each release includes native packages for amd64 and arm64. They contain the
`gecko` binary in `/usr/bin` and nothing else, and have no dependencies.
Download the one for your distribution from the release page (or your mirror)
and install it with the system package manager:

| Distribution | Install | Remove |
|---|---|---|
| Debian, Ubuntu | `sudo dpkg -i gecko_<version>_linux_amd64.deb` | `sudo dpkg -r gecko` |
| RHEL, Rocky, AlmaLinux, Fedora | `sudo rpm -i gecko_<version>_linux_amd64.rpm` | `sudo rpm -e gecko` |
| SLES, openSUSE | `sudo rpm -i gecko_<version>_linux_amd64.rpm` | `sudo rpm -e gecko` |
| Alpine | `sudo apk add --allow-untrusted gecko_<version>_linux_amd64.apk` | `sudo apk del gecko` |
| Arch | `sudo pacman -U gecko_<version>_linux_amd64.pkg.tar.zst` | `sudo pacman -R gecko` |

To upgrade, install the newer package the same way (`rpm -U` on RPM systems).

## Windows without the installer script

Download `gecko_<version>_windows_amd64.zip` (or `_arm64.zip` for Windows on
ARM), extract `gecko.exe`, and put it in a folder on `PATH`:

- for one user, `%LOCALAPPDATA%\gecko\bin`;
- for every user of a server, `C:\Program Files\gecko`, then add that folder
  to the machine `PATH` from an elevated prompt:

  ```powershell
  [Environment]::SetEnvironmentVariable("Path", $env:Path + ";C:\Program Files\gecko", "Machine")
  ```

To upgrade, replace `gecko.exe`. To uninstall, delete it and remove the folder
from `PATH`. Gecko writes nothing outside your project directories except a
snack download cache under `%LOCALAPPDATA%\gecko`, which can be deleted at
any time.

See [Platform Support](Platform-Support) for the versions Gecko is tested on.

## Download a binary

Download the right archive from [GitHub Releases](https://github.com/kicka5h/gecko-iac/releases/latest), extract it, and move the `gecko` binary to somewhere on your `PATH`.

| OS | Arch | File |
|---|---|---|
| macOS | Apple Silicon | `gecko_*_darwin_arm64.tar.gz` |
| macOS | Intel | `gecko_*_darwin_amd64.tar.gz` |
| Linux | x86_64 | `gecko_*_linux_amd64.tar.gz` |
| Linux | ARM64 | `gecko_*_linux_arm64.tar.gz` |
| Windows | x86_64 | `gecko_*_windows_amd64.zip` |
| Windows | ARM64 | `gecko_*_windows_arm64.zip` |

## Build from source

Gecko is a single static binary with no runtime dependencies. With Go
installed and the source tree on disk (a clone, a tarball, or a copy carried
into an isolated network):

```bash
go build -o gecko .          # add GOFLAGS=-mod=vendor after `go mod vendor` to build without network access
./gecko --version
```

Copy the binary anywhere on `PATH`. Nothing else needs to be installed, and
Gecko does not contact the project's hosting or any other service at run time.

## Install from a mirror or an air-gapped network

Release archives are plain `tar.gz`/`zip` files containing the `gecko` binary.
Put them on any internal file server or artifact store and install with the
same two steps: extract, then move `gecko` onto `PATH`. Check the archive
against the `gecko_<version>_checksums.txt` file published with the release.

## Verify

```bash
gecko --version
# 🦎 gecko Amalosia — v0.1.0
```

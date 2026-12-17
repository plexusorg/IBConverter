#!/bin/sh
# Makes sure a GitHub Actions runner has the current stable Rust, installing rustup if the runner
# doesn't come with it.
set -eu

if ! command -v rustup >/dev/null 2>&1; then
  case "$(uname -s)" in
    MINGW* | MSYS* | CYGWIN*)
      arch=x86_64
      [ "${RUNNER_ARCH:-}" = ARM64 ] && arch=aarch64
      curl -fsSLo rustup-init.exe "https://static.rust-lang.org/rustup/dist/$arch-pc-windows-msvc/rustup-init.exe"
      ./rustup-init.exe -y --profile minimal --default-toolchain none
      rm rustup-init.exe
      bin=$(cygpath -w "$HOME/.cargo/bin")
      ;;
    *)
      curl -fsSL https://sh.rustup.rs | sh -s -- -y --profile minimal --default-toolchain none
      bin=$HOME/.cargo/bin
      ;;
  esac
  echo "$bin" >> "$GITHUB_PATH"
  PATH=$HOME/.cargo/bin:$PATH
fi

rustup toolchain install stable --profile minimal
rustup default stable
rustc --version

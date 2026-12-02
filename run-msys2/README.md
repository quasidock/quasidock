# run-msys2, a MSYS2-based container runtime for Windows

`run-msys2` is an experimental OCI runtime that uses a MSYS2 distribution as
"base distro" for OCI images, providing POSIX environment for build tools
and a more consistent runtime than Quasidock's default "userspace-only" approach.

Design notes:

- [Per-container root layout](root-layout.md): giving each container its own
  `/` with the MSYS2 runtime.

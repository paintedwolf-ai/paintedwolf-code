# Establish where build inputs come from

1. Inspect the project's package manager, lockfile and CI install mode. Trace the changed inputs through direct dependencies, transitive resolution, build plugins, images and downloaded utilities. Include reusable actions that execute during installation.
2. Identify each input's trusted origin and immutable identity. Use the ecosystem's locked install and integrity checks. For separately downloaded tools, verify the expected digest or signature against a trusted release record before execution. A checksum supplied by the same unverified download cannot establish publisher identity.
3. Check registry and namespace rules for private packages. Keep installer credentials scoped to the intended registry. Determine whether install hooks are needed and which permissions they inherit.
4. Review the resolution diff for unexpected sources, additional executables, unsupported versions and unnecessary packages. Use `upgrade-dependencies` for a requested version change. Preserve the project's maintenance process so pinned inputs still receive updates.
5. Verify a clean install in the supported environment. Use an isolated fixture to establish that inconsistent resolution or an invalid integrity result stops the build. Record which scanners actually enforced policy and which merely emitted a report.

Example — a generator is downloaded outside the package manager. Record its version, platform, trusted release digest and verification step. A mismatch must stop the job before the generator runs.

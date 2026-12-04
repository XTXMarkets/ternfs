#!/usr/bin/env python3

# Copyright 2026 XTX Markets Technologies Limited
#
# SPDX-License-Identifier: GPL-2.0-or-later

"""Build an immutable, co-installable TernFS userspace release package."""

import argparse
import datetime
import hashlib
import json
import os
import re
import shutil
import stat
import subprocess
import sys
import tempfile
from pathlib import Path
from typing import Dict, List, NamedTuple, Optional, Sequence, Tuple


RELEASE_BINARIES = (
    "nfsd",
    "ternblocks",
    "terncdc",
    "terncli",
    "terndbtools",
    "terngc",
    "ternktools",
    "ternregistry",
    "ternregistryproxy",
    "ternshard",
    "ternweb",
)

REVISION_RE = re.compile(r"^[0-9a-f]{7,40}$")
PROJECT_VERSION_RE = re.compile(r"^[0-9]+(?:\.[0-9]+){2}$")
ARCHITECTURE_RE = re.compile(r"^[a-z0-9][a-z0-9-]*$")
BUILD_VARIANT_RE = re.compile(r"^[a-z0-9][a-z0-9.+-]*$")

MAINTAINER = "TernFS Authors <ternfs@users.noreply.github.com>"

BUILD_ID_SECTION = ".note.gnu.build-id"
# The note is namesz, descsz and type (4 bytes each), the name "GNU\0", and
# then the build ID.
BUILD_ID_OFFSET = 16


class ReleasePackages(NamedTuple):
    package: Path
    debug_package: Optional[Path]


def _run_git(repo_dir: Path, *args: str) -> str:
    return subprocess.check_output(
        ["git", "-C", str(repo_dir), *args],
        text=True,
    ).strip()


def git_revision(repo_dir: Path) -> str:
    revision = _run_git(repo_dir, "rev-parse", "HEAD")
    if not REVISION_RE.fullmatch(revision):
        raise ValueError(f"invalid git revision: {revision!r}")
    return revision


def require_clean_checkout(repo_dir: Path) -> None:
    status = _run_git(repo_dir, "status", "--porcelain")
    if status:
        raise RuntimeError("refusing to package a dirty checkout")


def project_version(repo_dir: Path) -> str:
    version = _run_git(repo_dir, "describe", "--tags", "--abbrev=0")
    if version.startswith("v"):
        version = version[1:]
    if not PROJECT_VERSION_RE.fullmatch(version):
        raise ValueError(f"git tag is not a supported release version: {version!r}")
    return version


def release_id(build_number: int, revision: str) -> str:
    if build_number < 1:
        raise ValueError("build number must be positive")
    if not REVISION_RE.fullmatch(revision):
        raise ValueError(f"invalid source revision: {revision!r}")
    return f"r{build_number}-g{revision[:12]}"


def package_version(version: str) -> str:
    if not PROJECT_VERSION_RE.fullmatch(version):
        raise ValueError(f"invalid project version: {version!r}")
    return f"{version}-1"


def _sha256(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as source:
        for chunk in iter(lambda: source.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def gnu_build_id(path: Path) -> str:
    """Return the GNU build ID of an ELF file as hex."""
    with tempfile.TemporaryDirectory(prefix="ternfs-build-id-") as temporary:
        note = Path(temporary) / "note"
        subprocess.run(
            [
                "objcopy",
                "--output-target=binary",
                f"--only-section={BUILD_ID_SECTION}",
                str(path),
                str(note),
            ],
            check=True,
        )
        contents = note.read_bytes()
    if len(contents) <= BUILD_ID_OFFSET or contents[12:BUILD_ID_OFFSET] != b"GNU\0":
        raise ValueError(f"binary has no GNU build ID: {path}")
    return contents[BUILD_ID_OFFSET:].hex()


def _strip_binary(source: Path, target: Path, debug_target: Path) -> None:
    # Mirrors debhelper's dh_strip for executables.
    subprocess.run(
        [
            "objcopy",
            "--only-keep-debug",
            "--compress-debug-sections",
            str(source),
            str(debug_target),
        ],
        check=True,
    )
    debug_target.chmod(stat.S_IRUSR | stat.S_IWUSR | stat.S_IRGRP | stat.S_IROTH)
    subprocess.run(
        [
            "objcopy",
            "--strip-all",
            "--remove-section=.comment",
            "--remove-section=.note",
            f"--add-gnu-debuglink={debug_target}",
            str(source),
            str(target),
        ],
        check=True,
    )


def _install_binaries(
    build_dir: Path,
    names: Sequence[str],
    destination: Path,
    debug_destination: Optional[Path],
) -> Tuple[List[Dict[str, object]], List[str]]:
    """Copy the named binaries, or strip them into debug_destination."""
    result = []
    build_ids = []
    destination.mkdir(parents=True)
    for name in names:
        source = build_dir / name
        if not source.is_file():
            raise FileNotFoundError(f"release binary not found: {source}")
        if not os.access(source, os.X_OK):
            raise PermissionError(f"release binary is not executable: {source}")

        target = destination / name
        if debug_destination is None:
            shutil.copy2(source, target)
        else:
            build_id = gnu_build_id(source)
            build_ids.append(build_id)
            debug_target = debug_destination / build_id[:2] / f"{build_id[2:]}.debug"
            debug_target.parent.mkdir(parents=True, exist_ok=True)
            _strip_binary(source, target, debug_target)
        target.chmod(
            stat.S_IRUSR
            | stat.S_IWUSR
            | stat.S_IXUSR
            | stat.S_IRGRP
            | stat.S_IXGRP
            | stat.S_IROTH
            | stat.S_IXOTH
        )
        result.append(
            {
                "name": name,
                "sha256": _sha256(target),
                "size": target.stat().st_size,
            }
        )
    return result, build_ids


def _installed_size_kib(package_root: Path) -> int:
    size = sum(path.stat().st_size for path in package_root.rglob("*") if path.is_file())
    return max(1, (size + 1023) // 1024)


def _normalize_mtimes(package_root: Path, created_epoch: int) -> None:
    for path in [package_root] + list(package_root.rglob("*")):
        os.utime(
            path,
            (created_epoch, created_epoch),
            follow_symlinks=False,
        )


def _write_control(
    package_root: Path,
    fields: Sequence[Tuple[str, str]],
    description: str,
) -> None:
    control_dir = package_root / "DEBIAN"
    control_dir.mkdir()
    fields = [
        *fields,
        ("Maintainer", MAINTAINER),
        ("Installed-Size", str(_installed_size_kib(package_root))),
        ("Description", description),
    ]
    control = "".join(f"{key}: {value}\n" for key, value in fields)
    (control_dir / "control").write_text(control, encoding="utf-8")


def _build_deb(package_root: Path, output: Path, created_epoch: int) -> None:
    _normalize_mtimes(package_root, created_epoch)
    environment = os.environ.copy()
    environment["SOURCE_DATE_EPOCH"] = str(created_epoch)
    subprocess.run(
        [
            "dpkg-deb",
            "--root-owner-group",
            "-Zgzip",
            "-z6",
            "--build",
            str(package_root),
            str(output),
        ],
        check=True,
        env=environment,
    )


def build_release_deb(
    *,
    build_dir: Path,
    output_dir: Path,
    build_number: int,
    revision: str,
    version: str,
    architecture: str = "amd64",
    build_variant: str = "alpine",
    created_epoch: Optional[int] = None,
    source_dirty: bool = False,
    debug_package: bool = False,
    binaries: Optional[Sequence[str]] = None,
) -> ReleasePackages:
    """Package the release binaries in build_dir, or with binaries, only
    those. A package of some of the binaries has a release ID ending in
    -<binary> for each of them, so it installs alongside the whole release of
    the same build."""
    if not ARCHITECTURE_RE.fullmatch(architecture):
        raise ValueError(f"invalid Debian architecture: {architecture!r}")
    if not BUILD_VARIANT_RE.fullmatch(build_variant):
        raise ValueError(f"invalid build variant: {build_variant!r}")
    names = RELEASE_BINARIES
    if binaries is not None:
        unknown = sorted(set(binaries) - set(RELEASE_BINARIES))
        if unknown:
            raise ValueError(f"not release binaries: {', '.join(unknown)}")
        if not binaries:
            raise ValueError("no binaries to package")
        # In release order, so that one set of binaries has one release ID.
        names = tuple(name for name in RELEASE_BINARIES if name in binaries)
    rid = release_id(build_number, revision)
    if names != RELEASE_BINARIES:
        rid = "-".join([rid, *names])
    deb_version = package_version(version)
    package_name = f"ternfs-release-{rid}"
    debug_package_name = f"{package_name}-dbgsym"
    output_dir.mkdir(parents=True, exist_ok=True)
    output = output_dir / f"{package_name}_{deb_version}_{architecture}.deb"
    # Ubuntu publishes automatic debug symbol packages as .ddeb.
    debug_output = (
        output_dir / f"{debug_package_name}_{deb_version}_{architecture}.ddeb"
    )
    outputs = [output, debug_output] if debug_package else [output]
    for path in outputs:
        if path.exists():
            raise FileExistsError(f"refusing to replace existing package: {path}")

    if created_epoch is None:
        created_epoch = int(os.environ.get("SOURCE_DATE_EPOCH", "0"))
    created = datetime.datetime.fromtimestamp(
        created_epoch,
        tz=datetime.timezone.utc,
    ).isoformat()

    with (
        tempfile.TemporaryDirectory(prefix="ternfs-release-") as temporary,
        tempfile.TemporaryDirectory(prefix=".ternfs-release-", dir=output_dir) as staging,
    ):
        package_root = Path(temporary) / "root"
        debug_root = Path(temporary) / "debug-root"
        release_root = package_root / "usr/lib/ternfs/releases" / rid
        installed, build_ids = _install_binaries(
            build_dir,
            names,
            release_root / "bin",
            debug_root / "usr/lib/debug/.build-id" if debug_package else None,
        )
        manifest = {
            "schema_version": 1,
            "release_id": rid,
            "source_revision": revision,
            "source_dirty": source_dirty,
            "build_number": build_number,
            "build_variant": build_variant,
            "created": created,
            "package": {
                "name": package_name,
                "version": deb_version,
                "architecture": architecture,
            },
            "binaries": installed,
        }
        (release_root / "release.json").write_text(
            json.dumps(manifest, indent=2, sort_keys=True) + "\n",
            encoding="utf-8",
        )
        _write_control(
            package_root,
            [
                ("Package", package_name),
                ("Version", deb_version),
                ("Architecture", architecture),
                ("Section", "admin"),
                ("Priority", "optional"),
            ],
            "immutable TernFS userspace release\n"
            " Co-installable server binaries and administrative tools for one\n"
            " source revision. Installing this package does not activate services.",
        )
        _build_deb(package_root, Path(staging) / output.name, created_epoch)
        if debug_package:
            _write_control(
                debug_root,
                [
                    ("Package", debug_package_name),
                    ("Version", deb_version),
                    ("Auto-Built-Package", "debug-symbols"),
                    ("Architecture", architecture),
                    ("Depends", f"{package_name} (= {deb_version})"),
                    ("Section", "debug"),
                    ("Priority", "optional"),
                    ("Build-Ids", " ".join(sorted(build_ids))),
                ],
                f"debug symbols for {package_name}",
            )
            _build_deb(debug_root, Path(staging) / debug_output.name, created_epoch)
        # Publish only complete packages and never replace a concurrent publisher.
        for path in outputs:
            os.link(Path(staging) / path.name, path)
    return ReleasePackages(output, debug_output if debug_package else None)


def _parse_args(argv: Optional[Sequence[str]] = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(
        description="Build an immutable TernFS userspace release .deb",
    )
    parser.add_argument("--build-number", required=True, type=int)
    parser.add_argument("--build-dir", type=Path, default=Path("build/alpine"))
    parser.add_argument("--output-dir", type=Path, default=Path("dist"))
    parser.add_argument("--architecture", default="amd64")
    parser.add_argument("--build-variant", default="alpine")
    parser.add_argument(
        "-g",
        "--ignore-git",
        action="store_true",
        help="package a checkout with uncommitted changes; release.json records source_dirty",
    )
    parser.add_argument(
        "--dbgsym",
        action="store_true",
        help="strip the binaries and write their debug info to a -dbgsym .ddeb",
    )
    parser.add_argument(
        "--binaries",
        nargs="+",
        choices=RELEASE_BINARIES,
        metavar="BINARY",
        help="package only these release binaries, as release r<build>-g<commit>-<binary>...",
    )
    return parser.parse_args(argv)


def main(argv: Optional[Sequence[str]] = None) -> int:
    args = _parse_args(argv)
    repo_dir = Path(__file__).resolve().parent.parent
    source_dirty = False
    if args.ignore_git:
        # The release ID still names HEAD, which the binaries may not match.
        source_dirty = bool(_run_git(repo_dir, "status", "--porcelain"))
        if source_dirty:
            print("warning: packaging a dirty checkout", file=sys.stderr)
    else:
        require_clean_checkout(repo_dir)
    revision = git_revision(repo_dir)
    created_epoch = int(_run_git(repo_dir, "show", "-s", "--format=%ct", revision))
    packages = build_release_deb(
        build_dir=args.build_dir.resolve(),
        output_dir=args.output_dir.resolve(),
        build_number=args.build_number,
        revision=revision,
        version=project_version(repo_dir),
        architecture=args.architecture,
        build_variant=args.build_variant,
        created_epoch=created_epoch,
        source_dirty=source_dirty,
        debug_package=args.dbgsym,
        binaries=args.binaries,
    )
    for package in packages:
        if package is not None:
            print(package)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

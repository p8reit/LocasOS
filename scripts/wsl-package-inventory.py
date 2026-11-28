"""Print the installed Debian packages recorded in a WSL rootfs tar."""
import argparse
import hashlib
import json
from pathlib import Path
import sys
import tarfile

STATUS_PATH = "var/lib/dpkg/status"
MAX_STATUS_BYTES = 32 * 1024 * 1024


def read_status(archive):
    status = None
    with tarfile.open(fileobj=archive, mode="r|") as tar:
        for member in tar:
            if member.name.removeprefix("./") != STATUS_PATH:
                continue
            if status is not None:
                raise ValueError("duplicate dpkg status in rootfs")
            if not member.isreg() or not 0 < member.size <= MAX_STATUS_BYTES:
                raise ValueError("invalid dpkg status member")
            with tar.extractfile(member) as source:
                status = source.read().decode("utf-8")
    if status is None:
        raise ValueError("missing dpkg status in rootfs")
    return status


def installed_packages(status):
    packages = {}
    fields = {}

    def add_package():
        if not fields:
            return
        state = fields["Status"].split()
        if len(state) != 3:
            raise ValueError("malformed dpkg package status")
        if state[2] != "installed":
            return
        name, architecture, version = (fields[key] for key in ("Package", "Architecture", "Version"))
        if not all(value and not any(char.isspace() for char in value)
                   for value in (name, architecture, version)):
            raise ValueError("invalid installed package identity")
        key = (name, architecture)
        if key in packages:
            raise ValueError("duplicate installed package identity")
        packages[key] = {"name": name, "architecture": architecture, "version": version}

    for line in status.splitlines():
        if not line:
            add_package()
            fields.clear()
        elif not line.startswith((" ", "\t")):
            name, value = line.split(":", 1)
            if name in fields:
                raise ValueError("duplicate dpkg field")
            fields[name] = value.strip()
    add_package()
    if not packages:
        raise ValueError("no installed Debian packages in dpkg status")
    return [packages[key] for key in sorted(packages)]


def inventory(path):
    with path.open("rb") as archive:
        digest = hashlib.file_digest(archive, "sha256").hexdigest()
        archive.seek(0)
        packages = installed_packages(read_status(archive))
    return {
        "schema": 1,
        "artifact": {"filename": path.name, "sha256": digest},
        "debian_packages": packages,
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("rootfs", type=Path, help="path to the uncompressed WSL rootfs tar")
    args = parser.parse_args()
    try:
        report = inventory(args.rootfs)
    except (OSError, tarfile.TarError, ValueError, KeyError) as error:
        print(f"Cannot build WSL package inventory: {error}", file=sys.stderr)
        return 1
    print(json.dumps(report, indent=2))
    return 0


if __name__ == "__main__":
    sys.exit(main())

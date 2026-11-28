import hashlib
import io
import json
from pathlib import Path
import subprocess
import sys
import tarfile
import tempfile
import unittest

SCRIPT = Path(__file__).resolve().parents[1] / "scripts/wsl-package-inventory.py"
STATUS_PATH = "var/lib/dpkg/status"
STATUS = b"""Package: zlib1g
Status: hold ok installed
Architecture: amd64
Version: 1:1.3.dfsg+really1.3.1-1
Description: compression library
 continued description

Package: old-package
Status: deinstall ok config-files

Package: apt
Status: install ok installed
Architecture: amd64
Version: 3.0.3
"""


class InventoryTest(unittest.TestCase):
    def run_inventory(self, members):
        with tempfile.TemporaryDirectory() as directory:
            archive = Path(directory) / "rootfs.tar"
            with tarfile.open(archive, "w") as tar:
                for name, content in members:
                    member = tarfile.TarInfo(name)
                    if content is None:
                        member.type = tarfile.SYMTYPE
                        member.linkname = "/var/lib/dpkg/status"
                        tar.addfile(member)
                    else:
                        member.size = len(content)
                        tar.addfile(member, io.BytesIO(content))
            digest = hashlib.sha256(archive.read_bytes()).hexdigest()
            result = subprocess.run([sys.executable, SCRIPT, archive], text=True, capture_output=True)
        return result, digest

    def test_exact_tar_and_installed_packages(self):
        result, digest = self.run_inventory([("./" + STATUS_PATH, STATUS), ("etc/example", b"other")])
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(json.loads(result.stdout), {
            "schema": 1,
            "artifact": {"filename": "rootfs.tar", "sha256": digest},
            "debian_packages": [
                {"name": "apt", "architecture": "amd64", "version": "3.0.3"},
                {"name": "zlib1g", "architecture": "amd64", "version": "1:1.3.dfsg+really1.3.1-1"},
            ],
        })

    def test_rejects_missing_linked_duplicate_and_malformed_status(self):
        for members in (
            [],
            [(STATUS_PATH, None)],
            [(STATUS_PATH, STATUS), ("./" + STATUS_PATH, STATUS)],
            [(STATUS_PATH, b"Package: malformed\nStatus: install ok installed\n")],
            [(STATUS_PATH, STATUS + b"\n" + STATUS)],
        ):
            with self.subTest(members=members):
                result, _ = self.run_inventory(members)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(result.stdout, "")


if __name__ == "__main__":
    unittest.main()

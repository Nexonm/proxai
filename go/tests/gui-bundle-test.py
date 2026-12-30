"""Exercise bundle wiring with mocked compilers and OS integration commands."""

import json
import os
from pathlib import Path
import plistlib
import subprocess
import sys
import tempfile
import unittest


class BundleTest(unittest.TestCase):
    def test_process_names_and_legacy_entry_points(self):
        build = Path(__file__).resolve().parents[1] / "gui-build.sh"
        with tempfile.TemporaryDirectory(prefix="proxai-bundle-test-") as temp:
            root = Path(temp).resolve()
            commands = root / "commands"
            commands.mkdir()
            log = root / "calls.jsonl"
            for name in ("go", "codesign", "osascript", "open", "launchctl"):
                tool = commands / name
                tool.write_text(
                    f"#!{sys.executable}\n"
                    "import json, os, pathlib, sys\n"
                    "name = pathlib.Path(sys.argv[0]).name\n"
                    "with open(os.environ['PROXAI_BUNDLE_TEST_COMMAND_LOG'], 'a') as f:\n"
                    "    f.write(json.dumps([name] + sys.argv[1:]) + '\\n')\n"
                    "if name == 'go':\n"
                    "    pathlib.Path(sys.argv[sys.argv.index('-o') + 1]).write_bytes(b'test executable')\n"
                    "sys.exit(1 if name == 'launchctl' else 0)\n"
                )
                tool.chmod(0o755)
            env = dict(os.environ)
            env["PATH"] = str(commands) + os.pathsep + os.defpath
            env["PROXAI_BUNDLE_TEST_COMMAND_LOG"] = str(log)
            dest = root / "Applications"
            dest.mkdir()
            subprocess.run(["/bin/bash", str(build), str(dest)], env=env, check=True, capture_output=True)
            app = dest / "Proxai.app"
            macos = app / "Contents/MacOS"
            info = plistlib.loads((app / "Contents/Info.plist").read_bytes())
            self.assertEqual(info["CFBundleIdentifier"], "com.nexonm.proxai.gui")
            self.assertEqual(info["CFBundleExecutable"], "Proxai-gui")
            self.assertEqual(info["CFBundleIconFile"], "Proxai.icns")
            expected_icon = build.parent / "cmd/clp-gui/icons/Proxai.icns"
            self.assertEqual((app / "Contents/Resources/Proxai.icns").read_bytes(), expected_icon.read_bytes())
            self.assertEqual(info["CFBundleName"], "Proxai-gui")
            self.assertEqual(info["CFBundleDisplayName"], "Proxai-gui")
            for old, new in (("proxai", "Proxai-service"), ("clp-gui", "Proxai-gui")):
                self.assertTrue((macos / old).is_symlink())
                self.assertEqual(os.readlink(macos / old), new)
                self.assertEqual((macos / old).resolve(), macos / new)
                self.assertTrue((macos / new).is_file())
            calls = [json.loads(line) for line in log.read_text().splitlines()]
            signing = [call[-1] for call in calls if call[0] == "codesign"]
            self.assertEqual(Path(signing[0]).name, "Proxai-service")
            self.assertEqual(Path(signing[1]).name, "Proxai.app")
            self.assertIn(["osascript", "-e", 'tell application id "com.nexonm.proxai.gui" to quit'], calls)
            self.assertIn(["open", str(app)], calls)
            # The packaging path never touches the running application or service.
            log.write_text("")
            package_dest = root / "package"
            subprocess.run(["/bin/bash", str(build), "--package", str(package_dest)], env=env, check=True, capture_output=True)
            self.assertTrue((package_dest / "Proxai.app/Contents/MacOS/Proxai-service").exists())
            self.assertEqual((package_dest / "Proxai.app/Contents/Resources/Proxai.icns").read_bytes(), expected_icon.read_bytes())
            package_calls = [json.loads(line) for line in log.read_text().splitlines()]
            self.assertNotIn("osascript", {call[0] for call in package_calls})
            self.assertNotIn("open", {call[0] for call in package_calls})
            self.assertNotIn("launchctl", {call[0] for call in package_calls})
            # Refuse to overwrite any existing application in package mode.
            blocked = subprocess.run(["/bin/bash", str(build), "--package", str(dest)], env=env, capture_output=True)
            self.assertNotEqual(blocked.returncode, 0)
            self.assertTrue((app / "Contents/MacOS/Proxai-service").is_file())


if __name__ == "__main__":
    unittest.main()

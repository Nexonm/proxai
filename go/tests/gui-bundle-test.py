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
            for name in ("go", "codesign", "osascript", "open", "launchctl", "xcrun"):
                tool = commands / name
                tool.write_text(
                    f"#!{sys.executable}\n"
                    "import json, os, pathlib, sys\n"
                    "name = pathlib.Path(sys.argv[0]).name\n"
                    "with open(os.environ['PROXAI_BUNDLE_TEST_COMMAND_LOG'], 'a') as f:\n"
                    "    f.write(json.dumps([name] + sys.argv[1:]) + '\\n')\n"
                    "if name == 'go':\n"
                    "    if sys.argv[1:3] == ['env', 'GOARCH']:\n"
                    "        print('arm64')\n"
                    "    elif sys.argv[1:3] == ['version', '-m']:\n"
                    "        target = pathlib.Path(sys.argv[3]).read_text()\n"
                    "        osname, arch, kind = target.split('-')\n"
                    "        lines = pathlib.Path(os.environ['PROXAI_TEST_LICENSE_MANIFEST']).read_text().splitlines()\n"
                    "        version = next(l.split('\\t')[1] for l in lines if l.startswith('go-toolchain\\t'))\n"
                    "        print(sys.argv[3] + ': ' + version)\n"
                    "        command = {'gui':'clp-gui','service':'clp','awg':'clp-awg-server'}[kind]\n"
                    "        print('\\tpath\\tproxai/cmd/' + command)\n"
                    "        for line in lines:\n"
                    "            if line.startswith(target + '\\t'):\n"
                    "                record = line.split('\\t', 1)[1]\n"
                    "                if os.environ.get('PROXAI_TEST_UNAUDITED_DEP'):\n"
                    "                    record = record.rsplit('\\t',1)[0] + '\\th1:invalid'\n"
                    "                print('\\tdep\\t' + record)\n"
                    "        for flag in ['-trimpath=true', 'GOOS='+osname, 'GOARCH='+arch, 'CGO_ENABLED='+('0' if kind=='awg' else '1')]:\n"
                    "            print('\\tbuild\\t' + flag)\n"
                    "        if kind == 'gui': print('\\tbuild\\t-tags=production')\n"
                    "    else:\n"
                    "        kind = {'./cmd/clp':'service','./cmd/clp-gui':'gui','./cmd/clp-awg-server':'awg'}[sys.argv[-1]]\n"
                    "        target = os.environ.get('GOOS', 'darwin') + '-' + os.environ.get('GOARCH', 'arm64') + '-' + kind\n"
                    "        pathlib.Path(sys.argv[sys.argv.index('-o') + 1]).write_text(target)\n"
                    "if name == 'xcrun':\n"
                    "    if sys.argv[1] == '--find': print('/usr/bin/' + sys.argv[2])\n"
                    "    elif sys.argv[1] == '--show-sdk-version': print('13.0')\n"
                    "    else: print('Apple clang mock version')\n"
                    "sys.exit(1 if name == 'launchctl' else 0)\n"
                )
                tool.chmod(0o755)
            env = dict(os.environ)
            env["PATH"] = str(commands) + os.pathsep + os.defpath
            env["PROXAI_BUNDLE_TEST_COMMAND_LOG"] = str(log)
            env["PROXAI_TEST_LICENSE_MANIFEST"] = str(build.parent / "licenses/module-manifest.tsv")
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
            license_root = package_dest / "Proxai.app/Contents/Resources/ThirdPartyLicenses"
            self.assertEqual((license_root.parent / "LICENSE").read_bytes(), (build.parent.parent / "LICENSE").read_bytes())
            repo_licenses = build.parent / "licenses"
            for name in ("NOTICE.txt", "SOURCE-NOTICES.txt", "module-manifest.tsv", "license-files.tsv"):
                self.assertEqual((license_root / name).read_bytes(), (repo_licenses / name).read_bytes())
            self.assertEqual(
                (license_root / "THIRD_PARTY_AWG_LICENSES.txt").read_bytes(),
                (build.parent / "THIRD_PARTY_AWG_LICENSES.txt").read_bytes(),
            )
            expected_texts = {f.relative_to(repo_licenses): f.read_bytes()
                              for f in (repo_licenses / "texts").rglob("*") if f.is_file()}
            actual_texts = {f.relative_to(license_root): f.read_bytes()
                            for f in (license_root / "texts").rglob("*") if f.is_file()}
            self.assertGreater(len(expected_texts), 30)
            self.assertEqual(actual_texts, expected_texts)
            self.assertEqual({f.name for f in (license_root / "BuildInfo").iterdir()}, {
                "darwin-arm64-gui.txt", "darwin-arm64-service.txt",
                "linux-amd64-awg.txt", "linux-arm64-awg.txt", "native-compiler.txt",
            })
            package_calls = [json.loads(line) for line in log.read_text().splitlines()]
            self.assertNotIn("osascript", {call[0] for call in package_calls})
            self.assertNotIn("open", {call[0] for call in package_calls})
            self.assertNotIn("launchctl", {call[0] for call in package_calls})
            # Refuse to overwrite any existing application in package mode.
            blocked = subprocess.run(["/bin/bash", str(build), "--package", str(dest)], env=env, capture_output=True)
            self.assertNotEqual(blocked.returncode, 0)
            self.assertTrue((app / "Contents/MacOS/Proxai-service").is_file())
            # A changed linked checksum must block distribution rather than
            # shipping stale license notices alongside an unknown binary.
            invalid_dest = root / "unaudited-package"
            invalid_env = dict(env, PROXAI_TEST_UNAUDITED_DEP="1")
            invalid = subprocess.run(["/bin/bash", str(build), "--package", str(invalid_dest)], env=invalid_env, capture_output=True)
            self.assertNotEqual(invalid.returncode, 0)
            self.assertIn(b"License audit failed", invalid.stderr)
            self.assertFalse((invalid_dest / "Proxai.app").exists())


if __name__ == "__main__":
    unittest.main()

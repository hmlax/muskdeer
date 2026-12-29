import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'deploy'))
from colima_autostart import Autostart, boot_session, process_owner

BOOT = '11111111-2222-3333-4444-555555555555'
NEXT_BOOT = '66666666-7777-8888-9999-000000000000'

# A stand-in that keeps the VM state in files and fails the first N starts.
FAKE = '''#!/bin/sh
root=$(dirname "$0")
echo "$*" >> "$root/calls"
case "$1" in
status) test -e "$root/running" ;;
start)
  left=$(cat "$root/failures" 2>/dev/null || echo 0)
  if [ "$left" -gt 0 ]; then echo $((left - 1)) > "$root/failures"; exit 1; fi
  touch "$root/running" ;;
esac
'''


class ColimaAutostartTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        self.colima = self.root / 'colima'
        self.colima.write_text(FAKE)
        self.colima.chmod(0o755)
        self.state = self.root / 'state'
        self.home = self.root / 'home'
        self.slept = []
        self.now = 0

    def sleep(self, seconds):
        self.slept.append(seconds)
        self.now += seconds

    def autostart(self, boot=BOOT, **options):
        options.setdefault('network', lambda: True)
        return Autostart(
            self.state, self.colima, home=self.home, boot=lambda: boot,
            sleep=self.sleep, clock=lambda: self.now, **options,
        )

    def starts(self):
        calls = self.root / 'calls'
        lines = calls.read_text().splitlines() if calls.exists() else []
        return [line for line in lines if line.startswith('start')]

    def log(self):
        return (self.state / 'autostart.log').read_text()

    def test_starts_a_stopped_vm_once_per_boot(self):
        self.assertEqual(self.autostart().run(), 0)
        self.assertEqual(self.starts(), ['start --profile default'])
        self.assertIn('READY after attempt 1', self.log())

        # Stopped on purpose, then cron restarts within the same boot.
        (self.root / 'running').unlink()
        self.assertEqual(self.autostart().run(), 0)
        self.assertEqual(len(self.starts()), 1)

        self.assertEqual(self.autostart(boot=NEXT_BOOT).run(), 0)
        self.assertEqual(len(self.starts()), 2)

    def test_leaves_a_running_vm_alone(self):
        (self.root / 'running').touch()
        self.assertEqual(self.autostart().run(), 0)
        self.assertEqual(self.starts(), [])
        self.assertEqual((self.state / 'autostart.boot').read_text().strip(), BOOT)

    def test_off_switch_prevents_the_start(self):
        self.state.mkdir()
        (self.state / 'autostart.off').touch()
        self.assertEqual(self.autostart().run(), 0)
        self.assertEqual(self.starts(), [])

    def test_retries_until_the_vm_runs(self):
        (self.root / 'failures').write_text('4')
        self.assertEqual(self.autostart().run(), 0)
        self.assertEqual(len(self.starts()), 5)
        self.assertEqual(self.slept, [15, 30, 60, 60])

    def test_gives_up_after_the_last_attempt(self):
        (self.root / 'failures').write_text('99')
        self.assertEqual(self.autostart(attempts=3).run(), 1)
        self.assertEqual(len(self.starts()), 3)
        self.assertIn('GAVE UP', self.log())

    def test_a_hung_start_is_retried(self):
        self.colima.write_text(FAKE.replace('start)', 'start) test -e "$root/hung" || { touch "$root/hung"; exec sleep 30; }'))
        self.assertEqual(self.autostart(start_timeout=1).run(), 0)
        self.assertIn('FAILED attempt 1: timeout', self.log())
        self.assertIn('READY after attempt 2', self.log())

    def test_waits_for_the_network_but_not_forever(self):
        answers = iter([False, False, True])
        self.assertEqual(self.autostart(network=lambda: next(answers)).run(), 0)
        self.assertEqual(self.slept, [3, 3])
        self.assertNotIn('NETWORK not ready', self.log())

        (self.root / 'running').unlink()
        self.assertEqual(self.autostart(boot=NEXT_BOOT, network=lambda: False, network_wait=9).run(), 0)
        self.assertIn('NETWORK not ready after 9s', self.log())
        self.assertEqual(len(self.starts()), 2)

    def test_an_interrupted_run_is_repeated(self):
        def interrupted():
            raise KeyboardInterrupt
        with self.assertRaises(KeyboardInterrupt):
            self.autostart(network=interrupted).run()
        self.assertEqual(self.autostart().run(), 0)
        self.assertEqual(len(self.starts()), 1)

    def test_two_runs_do_not_overlap(self):
        def overlapping():
            self.assertEqual(self.autostart().run(), 0)
            return True
        self.assertEqual(self.autostart(network=overlapping).run(), 0)
        self.assertEqual(len(self.starts()), 1)

    def test_clears_only_pid_files_that_name_another_process(self):
        instance = self.home / '_lima' / 'colima'
        network = self.home / '_lima' / '_networks' / 'user-v2'
        other = self.home / '_lima' / 'colima-other'
        for path in (instance, network, other):
            path.mkdir(parents=True)
        mine, theirs = os.getuid(), os.getuid() + 1
        owners = {
            10: (mine, '/opt/homebrew/bin/limactl hostagent'),
            11: (theirs, '/opt/homebrew/bin/limactl hostagent'),
            12: (mine, '/usr/bin/tail /tmp/limactl.log'),
        }
        kept = instance / 'ha.pid'
        kept.write_text('10\n')
        untouched = other / 'ha.pid'
        untouched.write_text('12\n')
        cleared = {'vz.pid': '11\n', 'gone.pid': '13\n', 'broken.pid': 'x'}
        for name, text in cleared.items():
            (instance / name).write_text(text)
        (network / 'usernet_user-v2.pid').write_text('12\n')

        self.assertEqual(self.autostart(owner=owners.get).run(), 0)
        self.assertTrue(kept.exists())
        self.assertTrue(untouched.exists())
        self.assertEqual([p.name for p in instance.glob('*.pid')], ['ha.pid'])
        self.assertEqual(list(network.glob('*.pid')), [])

    def test_reads_real_process_owners(self):
        self.assertEqual(process_owner(os.getpid())[0], os.getuid())
        finished = subprocess.Popen(['/usr/bin/true'])
        finished.wait()
        self.assertIsNone(process_owner(finished.pid))

    @unittest.skipUnless(sys.platform == 'darwin', 'the boot session is a macOS value')
    def test_reads_the_real_boot_session(self):
        self.assertEqual(boot_session(), boot_session())


if __name__ == '__main__':
    unittest.main()

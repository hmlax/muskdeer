#!/usr/bin/env python3
"""Start the Colima VM once after a host boot, without anyone logging in.

The target account is not an administrator and does not log in on the console,
so it can own neither a LaunchDaemon nor a loaded LaunchAgent. The system cron
runs its @reboot entry instead. Containers come back through their own restart
policy; this program never creates, stops or edits one.

cron runs @reboot entries whenever the daemon itself starts, not only at boot.
The boot session is therefore recorded, so a VM someone stopped on purpose
stays stopped until the host really reboots.
"""

import argparse
import datetime
import fcntl
import os
from pathlib import Path
import re
import socket
import subprocess
import sys
import time


NETWORK_PROBE = ('fapi.binance.com', 443)
RETRY_DELAYS = (15, 30, 60)
LOG_LIMIT = 1 << 20


def boot_session():
    result = subprocess.run(
        ['/usr/sbin/sysctl', '-n', 'kern.bootsessionuuid'],
        check=True, capture_output=True, text=True, timeout=10,
    )
    value = result.stdout.strip()
    if not re.fullmatch(r'[0-9A-Fa-f-]{36}', value):
        raise RuntimeError('the host did not report a boot session')
    return value


def network_ready(address=NETWORK_PROBE, timeout=3):
    try:
        with socket.create_connection(address, timeout=timeout):
            return True
    except OSError:
        return False


def process_owner(pid):
    """Return (uid, command) of a live process, or None."""
    result = subprocess.run(
        ['/bin/ps', '-o', 'uid=,command=', '-p', str(pid)],
        capture_output=True, text=True, timeout=10,
    )
    fields = result.stdout.strip().split(None, 1)
    if result.returncode != 0 or len(fields) != 2:
        return None
    return int(fields[0]), fields[1]


class Autostart:
    def __init__(self, state, colima, profile='default', home=None, network_wait=180,
                 attempts=10, start_timeout=600, boot=boot_session,
                 network=network_ready, owner=process_owner, sleep=time.sleep,
                 clock=time.monotonic):
        if attempts <= 0 or start_timeout <= 0 or network_wait < 0:
            raise ValueError('start limits must be positive')
        self.state = Path(state)
        self.colima = str(colima)
        self.profile = profile
        self.home = Path(home) if home else Path.home() / '.colima'
        self.network_wait = network_wait
        self.attempts = attempts
        self.start_timeout = start_timeout
        self.boot = boot
        self.network = network
        self.owner = owner
        self.sleep = sleep
        self.clock = clock
        self.log_path = self.state / 'autostart.log'
        self.marker = self.state / 'autostart.boot'
        self.disabled = self.state / 'autostart.off'

    def log(self, message):
        stamp = datetime.datetime.now(datetime.timezone.utc).strftime('%Y-%m-%dT%H:%M:%SZ')
        with self._log_file() as output:
            output.write('%s %s\n' % (stamp, message))

    def _log_file(self):
        descriptor = os.open(self.log_path, os.O_WRONLY | os.O_CREAT | os.O_APPEND, 0o600)
        return os.fdopen(descriptor, 'a')

    def run(self):
        self.state.mkdir(mode=0o700, parents=True, exist_ok=True)
        lock = os.open(self.state / 'autostart.lock', os.O_RDWR | os.O_CREAT | os.O_CLOEXEC, 0o600)
        try:
            try:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError:
                return 0
            return self._run_once()
        finally:
            os.close(lock)

    def _run_once(self):
        if self.log_path.exists() and self.log_path.stat().st_size > LOG_LIMIT:
            self.log_path.replace(self.log_path.with_suffix('.log.1'))
        boot = self.boot()
        if self.marker.exists() and self.marker.read_text().strip() == boot:
            self.log('SKIP this boot was already handled')
            return 0
        result = self._start()
        # Written last: a run cut short is repeated, a finished one is not.
        temporary = self.marker.with_suffix('.tmp')
        temporary.write_text(boot + '\n')
        temporary.replace(self.marker)
        return result

    def _start(self):
        if self.disabled.exists():
            self.log('SKIP %s exists' % self.disabled.name)
            return 0
        if self._running():
            self.log('SKIP the VM is already running')
            return 0
        self._await_network()
        for attempt in range(1, self.attempts + 1):
            if self.disabled.exists():
                self.log('STOP %s appeared' % self.disabled.name)
                return 0
            self._clear_stale_pids()
            self.log('START attempt %d of %d' % (attempt, self.attempts))
            code = self._colima('start', timeout=self.start_timeout)
            if code == 0 and self._running():
                self.log('READY after attempt %d' % attempt)
                return 0
            self.log('FAILED attempt %d: %s' % (attempt, code))
            if attempt < self.attempts:
                self.sleep(RETRY_DELAYS[min(attempt, len(RETRY_DELAYS)) - 1])
        self.log('GAVE UP the VM is not running')
        return 1

    def _await_network(self):
        # Local containers do not need the network, so a missing link delays
        # the start but never prevents it.
        deadline = self.clock() + self.network_wait
        while not self.network():
            if self.clock() >= deadline:
                self.log('NETWORK not ready after %ds, starting anyway' % self.network_wait)
                return
            self.sleep(3)

    def _running(self):
        return self._colima('status', timeout=60) == 0

    def _colima(self, command, timeout):
        # Output goes to a file, never a pipe: the VM processes that a start
        # leaves behind would otherwise hold the pipe open.
        with self._log_file() as output:
            try:
                return subprocess.run(
                    [self.colima, command, '--profile', self.profile],
                    stdin=subprocess.DEVNULL, stdout=output, stderr=output, timeout=timeout,
                ).returncode
            except subprocess.TimeoutExpired:
                return 'timeout'
            except OSError as error:
                return error.strerror or 'cannot run colima'

    def _clear_stale_pids(self):
        """Drop PID files left by a power loss that now name another process.

        Lima removes a file whose process is gone, but takes any live process
        with the same number for its own and then refuses to start.
        """
        instance = 'colima' if self.profile == 'default' else 'colima-' + self.profile
        lima = self.home / '_lima'
        for path in sorted([*(lima / instance).glob('*.pid'), *(lima / '_networks').glob('*/*.pid')]):
            try:
                pid = int(path.read_text().strip())
            except (OSError, ValueError):
                pid = 0
            owner = self.owner(pid) if pid > 0 else None
            if owner and owner[0] == os.getuid() and 'limactl' in owner[1].split(None, 1)[0]:
                continue
            self.log('CLEAR stale %s' % path.relative_to(lima))
            path.unlink(missing_ok=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument('--state-dir', required=True, type=Path)
    parser.add_argument('--colima', default='/opt/homebrew/bin/colima')
    parser.add_argument('--profile', default='default')
    arguments = parser.parse_args()
    # cron supplies only /usr/bin:/bin; colima needs limactl and docker.
    os.environ['PATH'] = '%s:/usr/bin:/bin:/usr/sbin:/sbin' % Path(arguments.colima).parent
    return Autostart(
        arguments.state_dir, arguments.colima, arguments.profile,
        home=os.environ.get('COLIMA_HOME'),
    ).run()


if __name__ == '__main__':
    sys.exit(main())

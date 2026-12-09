#!/usr/bin/env python3

# Copyright 2025 XTX Markets Technologies Limited
#
# SPDX-License-Identifier: GPL-2.0-or-later

import os
import argparse
from pathlib import Path

from common import *

parser = argparse.ArgumentParser()
parser.add_argument('--functional', action='store_true')
parser.add_argument('--integration', action='store_true')
parser.add_argument('--short', action='store_true')
parser.add_argument('--kmod', action='store_true')
parser.add_argument('--nfs', action='store_true', help='Run the NFS integration tests in the QEMU VM (reuses the kmod VM image)')
parser.add_argument('--nfsd', action='store_true', help='Run the nfsd cluster and libnfs tests against the built binaries')
parser.add_argument('--build', action='store_true')
parser.add_argument('--docker', action='store_true', help='Build and run in docker image')
parser.add_argument('--prepare-image', default=None, type=str, help='Build the kmod image given the provided base image')
parser.add_argument('--kmod-config', default=None, choices=['lockdep'], help='With --prepare-image, merge kmod/config-<name>.fragment into the kernel config')
parser.add_argument('--leader-only', action='store_true', help='Run only LogsDB leader with LEADER_NO_FOLLOWERS')
parser.add_argument('--close-tracker-object', default=None, type=str, help='Run fuse driver with the given close tracker object')
parser.add_argument('--filter', default=None, type=str, help='Regex to filter test names')
args = parser.parse_args()

script_dir = os.path.dirname(os.path.realpath(__file__))
os.chdir(script_dir)

def is_rootless_docker() -> bool:
    """Checks if the Docker daemon is running in rootless mode."""
    try:
        result = subprocess.run(['docker', 'info', '-f', '{{json .SecurityOptions}}'],
            capture_output=True,
            text=True,
            check=True
        )
        return 'rootless' in result.stdout

    except subprocess.CalledProcessError:
        print("Warning: Could not connect to Docker daemon.", file=sys.stderr)
        return False
    except FileNotFoundError:
        print("Error: Docker command not found. Is Docker installed?", file=sys.stderr)
        sys.exit(1)

def run_docker_unbuffered(docker_args, args):
    # See <https://groups.google.com/g/seastar-dev/c/r7W-Kqzy9O4>
    # for motivation for `--security-opt seccomp=unconfined`,
    # the `--pids-limit -1` is not something I hit but it seems
    # like a good idea.
    container = 'ghcr.io/xtxmarkets/ternfs-ubuntu-build:2026-03-11'
    cmd = ['docker', 'run', '--ulimit', 'nofile=65536:65536', '--pids-limit', '-1', '--security-opt', 'seccomp=unconfined', '--mount', f'type=bind,src={script_dir},dst=/ternfs', '--cap-add', 'SYS_ADMIN', '--privileged', '--rm', '-i']
    if not is_rootless_docker():
        cmd += ['-e', f'UID={os.getuid()}', '-e', f'GID={os.getgid()}']
    run_cmd_unbuffered(
         cmd + docker_args + [container] + args
    )

if args.build:
    bold_print('building')
    for r in (['ubuntu', 'ubuntusanitized', 'ubuntuvalgrind'] if args.docker else ['release', 'sanitized', 'valgrind']):
        wait_cmd(run_cmd(['./build.sh', r]))
    if args.docker:
        run_docker_unbuffered(['-w', '/ternfs/kmod'], ['make', 'bincode_tests', 'registry_tests'])
    else:
        wait_cmd(run_cmd(['make', 'bincode_tests', 'registry_tests'], cwd='kmod'))

if args.functional:
    bold_print('functional tests')
    if args.docker:
        bold_print('starting functional tests in docker')
        container = 'ghcr.io/xtxmarkets/ternfs-ubuntu-build:2026-03-11'
        run_docker_unbuffered(
            ['-w', '/ternfs'], ['./cpp/tests.sh']
        )
        run_docker_unbuffered(
            ['-w', '/ternfs/kmod'], ['./bincode_tests']
        )
        run_docker_unbuffered(
            ['-w', '/ternfs/kmod'], ['./registry_tests']
        )
        run_docker_unbuffered(
            ['-w', '/ternfs/go'], ['go', 'test', './...']
        )
    else:
        wait_cmds([
            run_cmd(['./bincode_tests'], cwd='kmod'),
            run_cmd(['./registry_tests'], cwd='kmod'),
            run_cmd(['./cpp/tests.sh']),
            run_cmd(['go', 'test', './...'], cwd='go')
        ])

if args.nfsd:
    bold_print('nfsd tests')
    # Failed runs keep their run directories here; CI uploads their logs.
    tmp_dir = Path('go/nfsd/test/ci-tmp')
    tmp_dir.mkdir(parents=True, exist_ok=True)
    binaries = '/ternfs/build/ubuntu' if args.docker else str(Path('build/release').resolve())
    suites = [
        # Only the TestTern tests need the cluster. The package's untagged
        # tests run in the functional tests, and some of them measure the
        # whole process's heap, which the cluster client here disturbs.
        ('go', ['go', 'test', '-count=1', '-timeout', '20m', '-tags', 'ternnfs', '-run', '^TestTern', './nfsd/internal/server', '-binaries-dir', binaries]),
        ('go/nfsd/test', ['make', 'test-libnfs-cluster', 'GO_TEST_FLAGS=-short', f'TEST_ARGS=-binaries-dir {binaries}']),
    ]
    for cwd, cmd in suites:
        if args.docker:
            run_docker_unbuffered(['-w', f'/ternfs/{cwd}', '-e', f'TMPDIR=/ternfs/{tmp_dir}'], cmd)
        else:
            run_cmd_unbuffered(cmd, cwd=cwd, env=os.environ | {'TMPDIR': str(tmp_dir.resolve())})

if args.integration:
    integration_args = (['--short'] if args.short else []) + (['--leader-only'] if args.leader_only else []) + (['--close-tracker-object', args.close_tracker_object] if args.close_tracker_object else []) + (['--filter', args.filter] if args.filter else [])
    if args.docker:
        bold_print('starting integration tests in docker')
        run_docker_unbuffered(
            [],
            ['/ternfs/integration.py', '--docker'] + integration_args
        )
    else:
        run_cmd_unbuffered(
            ['./integration.py'] + integration_args
        )

if args.prepare_image:
    bold_print('prepare kmod image')
    run_cmd_unbuffered(['./kmod/ci_prepare.sh', args.prepare_image] + (['-config', args.kmod_config] if args.kmod_config else []))

if args.kmod:
    bold_print('kmod tests')
    run_cmd_unbuffered(['./kmod/ci.sh'] + (['-short'] if args.short else []) + (['-leader-only'] if args.leader_only else []) + (['-filter', args.filter] if args.filter else []))

if args.nfs:
    bold_print('nfs tests')
    run_cmd_unbuffered(['./ci_nfs.sh'] + (['-short'] if args.short else []) + (['-leader-only'] if args.leader_only else []) + (['-filter', args.filter] if args.filter else []))

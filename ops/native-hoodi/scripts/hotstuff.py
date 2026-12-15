#!/usr/bin/env python3
"""One native geth + morphnode per HotStuff-2 validator, with optional WAN simulation."""
import argparse
import asyncio
import contextlib
import fcntl
import json
import os
from pathlib import Path
import re
import secrets
import signal
import socket
import subprocess
import sys
import time
from urllib.request import Request, urlopen

from region_proxy import Mesh, REGIONS, matrix

ROOT = Path(__file__).resolve().parents[1]
BIN = ROOT / 'bin' / 'hotstuff'
GETH = BIN / 'geth'
BOOTNODE = BIN / 'bootnode'
NODE = BIN / 'morphnode'
TM = BIN / 'tendermint'
HOST = '127.0.0.1'


def arguments(argv):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('command', choices=['build', 'plan', 'up'],
                        help='build binaries in bin/hotstuff, print the JSON plan, or run the network')
    parser.add_argument('--nodes', '--node-count', type=int, choices=range(1, 9), help='validators (default 4 or length of explicit regions)')
    parser.add_argument('--regions', help='comma-separated placement, cycled if needed: ' + ','.join(REGIONS))
    parser.add_argument('--run-dir', type=Path, help='isolated state (default: run/hotstuff-{local|hoodi}-{N})')
    parser.add_argument('--l1-run', type=Path, help='native-hoodi deployment directory; needs L1_ETH_RPC. Otherwise local empty L1')
    parser.add_argument('--direct', action='store_true', help='bypass the proxies for a baseline')
    parser.add_argument('--delay-ms', type=float, help='override all one-way delays (default: regional matrix)')
    parser.add_argument('--jitter-ms', type=float, help='override all jitter amplitudes (default: regional matrix)')
    parser.add_argument('--loss-pct', type=float, default=0, help='virtual segment loss percentage (default: %(default)s)')
    parser.add_argument('--retry-ms', type=int, default=200, help='extra ms per simulated retry (default: %(default)s)')
    parser.add_argument('--matrix', type=Path, help='live JSON overrides: {"src:dst":{"delay":25,"jitter":1,"loss":2}}')
    parser.add_argument('--block-ms', type=int, default=10,
                        help='minimum HotStuff-2 block interval in ms (default: %(default)s; 0 allowed)')
    parser.add_argument('--timeout-ms', type=int, default=1500, help='view timeout in ms (default: %(default)s)')
    parser.add_argument('--check-blocks', type=int, default=0,
                        help='check finality this far above the highest initial geth head (default: 0, run until Ctrl-C)')
    parser.add_argument('--check-seconds', type=int, default=90, help='deadline for --check-blocks (default: %(default)s s)')
    args = parser.parse_args(argv)
    if args.direct and (args.matrix or args.loss_pct or args.delay_ms is not None or args.jitter_ms is not None):
        parser.error('--direct cannot apply network rules')
    for name in ('block_ms', 'timeout_ms', 'retry_ms', 'check_seconds'):
        minimum = 0 if name == 'block_ms' else 1
        if not minimum <= getattr(args, name) <= 60000:
            parser.error(f'--{name.replace("_", "-")} must be in {minimum}..60000')
    if args.timeout_ms <= args.block_ms:
        parser.error('--timeout-ms must be greater than --block-ms')
    if args.check_blocks < 0:
        parser.error('--check-blocks cannot be negative')
    if args.regions is not None:
        args.regions = [s.strip() for s in args.regions.split(',')]
    args.nodes = args.nodes or (len(args.regions) if args.regions is not None else 4)
    if args.run_dir is None:
        mode = 'hoodi' if args.l1_run else 'local'
        args.run_dir = ROOT / 'run' / f'hotstuff-{mode}-{args.nodes}'
    return args


def topology(args):
    places = args.regions if args.regions is not None else REGIONS
    count = args.nodes
    if count > 8 or (args.regions is not None and len(places) > count) or set(places) - set(REGIONS):
        raise ValueError('choose 1..8 nodes and at most that many regions from ' + ','.join(REGIONS))
    nodes = [dict(index=i, region=places[i % len(places)], el=30303+i, cl=26656+10*i,
                  rpc=8545+100*i, auth=8551+100*i, metrics=26660+10*i) for i in range(count)]
    links = []
    if not args.direct:
        for i in range(count):
            for j in range(count):
                if i == j:
                    continue
                for layer, base in [('cl', 32000), ('el', 31000)]:
                    links.append(dict(layer=layer, src=i, dst=j, listen=base+10*i+j, target=nodes[j][layer]))
    return dict(nodes=nodes, links=links)


def build():
    repo = ROOT.parents[1]
    if not (repo/'go-ethereum/cmd/geth').is_dir():
        raise ValueError('from the repository root: git submodule update --init go-ethereum')
    for binary, folder, package in [(GETH, 'go-ethereum', 'geth'), (BOOTNODE, 'go-ethereum', 'bootnode'),
                                     (NODE, 'node', 'node'), (TM, 'node', 'tendermint')]:
        binary.parent.mkdir(parents=True, exist_ok=True)
        env = os.environ.copy()
        if folder == 'go-ethereum':
            env['GOWORK'] = 'off'
        print('building', binary, flush=True)
        subprocess.run(['go', 'build', '-o', binary, './cmd/'+package], cwd=repo/folder, env=env, check=True)


def write_json(path, data):
    tmp = path.with_suffix('.tmp')
    tmp.write_text(json.dumps(data, indent=2) + '\n')
    tmp.replace(path)


def chain(l1):
    if l1:
        deployment = json.loads((l1/'deployment/hoodidev.json').read_text())
        queue = next((a['address'] for a in deployment if a['name'] == 'Proxy__L1MessageQueueWithGasPriceOracle'), '')
        height = int((l1/'state/start-block.dec').read_text())
        if not re.fullmatch('0x[0-9a-fA-F]{40}', queue) or height < 1:
            raise ValueError('missing queue address or invalid start block in --l1-run')
        genesis = json.loads((l1/'genesis/genesis-l2.json').read_text())
        if genesis['config']['chainId'] != 53077:
            raise ValueError('expected private Hoodi L2 chain ID 53077')
        return genesis, queue, height
    # Minimal empty L2 for local consensus experiments. No bridge, funded
    # accounts or predeploys. A real deployed genesis is used only with --l1-run.
    forks = ('homesteadBlock eip150Block eip155Block eip158Block byzantiumBlock '
             'constantinopleBlock petersburgBlock istanbulBlock berlinBlock londonBlock '
             'archimedesBlock shanghaiBlock bernoulliBlock curieBlock morph203Time '
             'viridianTime emeraldTime jadeForkTime celadonTime').split()
    config = dict.fromkeys(forks, 0)
    config.update(chainId=53077, terminalTotalDifficulty=0,
                  morph={'maxTxPayloadBytesPerBlock': 737280, 'feeVaultAddress': '0x'+'00'*19+'7b'})
    return dict(config=config, gasLimit='0x1c9c380', difficulty='0x0', alloc={}), '0x'+'00'*19+'01', 1


def prepare(run, plan, genesis, queue, height):
    nodes = plan['nodes']
    manifest = run/'identity.json'
    identity = dict(count=len(nodes), queue=queue, start=height)
    fresh = not manifest.exists()
    if fresh and any(p.name != '.lock' for p in run.iterdir()):
        raise ValueError('not an empty simulation directory; choose a new --run-dir')
    if fresh:
        write_json(run/'genesis.json', genesis)
        (run/'jwt').write_text(secrets.token_hex(32))
    elif (json.loads(manifest.read_text()) != identity or json.loads((run/'genesis.json').read_text()) != genesis):
        raise ValueError('validator count or chain changed; use a new --run-dir')
    peers, enodes, entries = [], [], []
    for n in nodes:
        i = n['index']
        home, el = run/f'node{i}', run/f'el{i}'
        cfg, key = home/'config', el/'geth/nodekey'
        if fresh:
            cfg.mkdir(parents=True)
            key.parent.mkdir(parents=True)
            subprocess.run([TM, 'gen-node-key', '--home', home], check=True, stdout=subprocess.DEVNULL)
            subprocess.run([NODE, 'hotstuff-keygen', '--output', cfg/'validator_key.json'], check=True, stdout=subprocess.DEVNULL)
            subprocess.run([BOOTNODE, '-genkey', key], check=True)
            subprocess.run([GETH, '--verbosity', '1', '--datadir', el, 'init', run/'genesis.json'], check=True)
        elif not all(p.exists() for p in (run/'jwt', key, el/'geth/chaindata', cfg/'node_key.json',
                                          cfg/'validator_key.json', cfg/'validator_key.json.initialized',
                                          home/'hotstuff/CURRENT', home/'node-data')):
            raise ValueError(f'incomplete state for node {i}; refusing to replace keys or voting history')
        peers.append(subprocess.check_output([TM, 'show-node-id', '--home', home], text=True).strip())
        enodes.append(subprocess.check_output([BOOTNODE, '-nodekey', key, '-writeaddress'], text=True).strip())
        public = json.loads((cfg/'validator_key.json').read_text())
        entries.append(dict(pubkey=public['pubkey']))
    ports = {(l['layer'], l['src'], l['dst']): l['listen'] for l in plan['links']}
    for n in nodes:
        i = n['index']
        cfg = run/f'node{i}/config'
        validators = cfg/'validators.json'
        if not fresh and json.loads(validators.read_text())['validators'] != entries:
            raise ValueError('validator identities changed; refusing to reuse state')
        write_json(validators, dict(validators=entries))
        def addresses(layer, ids):
            return [f'{key}@{HOST}:{ports.get((layer, i, j), nodes[j][layer])}'
                    for j, key in enumerate(ids) if j != i]
        persistent = ','.join(addresses('cl', peers))
        (cfg/'config.toml').write_text(f'''moniker = "validator-{i}"
[p2p]
laddr = "tcp://127.0.0.1:{n['cl']}"
persistent_peers = "{persistent}"
allow_duplicate_ip = true
addr_book_strict = false
pex = false
flush_throttle_timeout = "10ms"
[instrumentation]
prometheus = true
prometheus_listen_addr = "127.0.0.1:{n['metrics']}"
''')
        static = ['enode://'+addr for addr in addresses('el', enodes)]
        (run/f'el{i}.toml').write_text(f'''[Node.P2P]
ListenAddr = "127.0.0.1:{n['el']}"
StaticNodes = {json.dumps(static)}
''')
    write_json(manifest, identity)
    write_json(run/'region-topology.json', plan)


async def empty_l1(reader, writer):
    """The local syncer polls eth_blockNumber. A fixed head 0 precedes start=1."""
    try:
        header = await reader.readuntil(b'\r\n\r\n')
        length = int(re.search(rb'(?im)^Content-Length: *(\d+)', header)[1])
        if length > 4096:
            return
        request = json.loads(await reader.readexactly(length))
        reply = dict(jsonrpc='2.0', id=request['id'])
        if request['method'] == 'eth_blockNumber':
            reply['result'] = '0x0'
        else:
            reply['error'] = dict(code=-32601, message='local simulation: no L1')
        data = json.dumps(reply).encode()
        writer.write(b'HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nConnection: close\r\nContent-Length: '
                     + str(len(data)).encode() + b'\r\n\r\n' + data)
        await writer.drain()
    except (OSError, ValueError, KeyError, TypeError, asyncio.IncompleteReadError, asyncio.LimitOverrunError):
        pass
    finally:
        writer.close()


def rpc(port, method, params=()):
    body = json.dumps(dict(jsonrpc='2.0', method=method, params=params, id=1)).encode()
    request = Request(f'http://{HOST}:{port}', body, {'Content-Type': 'application/json'})
    with urlopen(request, timeout=2) as response:
        return json.load(response)['result']


def spawn(run, name, command, env):
    with (run/f'{name}.log').open('ab') as log:
        return subprocess.Popen(command, cwd=run, stdout=log, stderr=subprocess.STDOUT,
                                env=env, start_new_session=True)


def ensure_alive(children):
    for name, child in children.items():
        if child.poll() is not None:
            raise RuntimeError(f'{name} exited ({child.returncode}); inspect {name}.log')


async def stop(children):
    for child in children.values():
        if child.poll() is None:
            child.terminate()
    deadline = time.monotonic() + 12
    while any(c.poll() is None for c in children.values()) and time.monotonic() < deadline:
        await asyncio.sleep(.1)
    for child in children.values():
        if child.poll() is None:
            child.kill()
        child.wait()


async def ready(children, ports):
    pending = set(ports)
    end = time.monotonic() + 60
    while pending:
        ensure_alive(children)
        for port in list(pending):
            try:
                _, writer = await asyncio.open_connection(HOST, port)
                writer.close()
                pending.remove(port)
            except OSError:
                pass
        if time.monotonic() > end:
            raise RuntimeError(f'ports did not start: {pending}')
        await asyncio.sleep(.1)


def check_ports(plan):
    ports = [n[k] for n in plan['nodes'] for k in ('rpc', 'auth', 'el', 'cl', 'metrics')]
    ports.extend(link['listen'] for link in plan['links'])
    for port in ports:
        with socket.socket() as sock:
            sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            try:
                sock.bind((HOST, port))
            except OSError as exc:
                raise RuntimeError(f'port {port} unavailable: {exc}') from exc


def read_rules(args, regions):
    patches = json.loads(args.matrix.read_text()) if args.matrix else {}
    return matrix(regions, args.delay_ms, args.jitter_ms, args.loss_pct, patches)


async def monitor(args, plan, mesh, children, start, logs):
    nodes = plan['nodes']
    end = time.monotonic() + args.check_seconds
    target = start + args.check_blocks
    heights = [0] * len(nodes)
    previous_error = None
    while True:
        await asyncio.sleep(1)
        ensure_alive(children)
        if args.matrix:
            try:
                rules = read_rules(args, mesh.regions)
                if rules != mesh.rules:
                    mesh.update(rules)
                    print('updated link rules', flush=True)
                previous_error = None
            except (ValueError, OSError) as exc:
                if str(exc) != previous_error:
                    print('keeping previous rules:', exc, file=sys.stderr)
                    previous_error = str(exc)
        for i, log in enumerate(logs):
            for line in log:
                if 'finalized block' not in line and 'hotstuff started' not in line:
                    continue
                try:
                    record = json.loads(line)
                except ValueError:
                    continue
                if record.get('module') != 'hotstuff':
                    continue
                if record.get('_msg') == 'hotstuff started':
                    if record['validatorIndex'] != i or record['validators'] != len(nodes):
                        raise RuntimeError(f'node{i} did not start as the expected validator')
                    heights[i] = record['finalizedBlock']
                elif record.get('_msg') == 'finalized block':
                    heights[i] = record['number']
        write_json(args.run_dir/'stats.json', dict(finalized=heights, matrix=mesh.rules,
                                                  connections=len(mesh.connections), links=mesh.stats))
        print(f'finalized={heights} proxy_connections={len(mesh.connections)}', flush=True)
        if not args.check_blocks:
            continue
        if min(heights) >= target:
            hashes = [rpc(n['rpc'], 'eth_getBlockByNumber', [hex(target), False])['hash'] for n in nodes]
            if len(set(hashes)) != 1:
                raise RuntimeError(f'divergent L2 hashes at {target}: {hashes}')
            if plan['links'] and any(not any(k.startswith(layer+':') and v['bytes'] for k, v in mesh.stats.items())
                                     for layer in ('el', 'cl')):
                raise RuntimeError('missing EL or consensus proxy traffic')
            print(f'PASS: all validators finalized through #{target}, common hash {hashes[0]}')
            return
        if time.monotonic() >= end:
            raise RuntimeError(f'not all validators finalized #{target} before the deadline')


async def up(args, plan, regions, rules):
    run = args.run_dir
    if args.l1_run and not os.getenv('L1_ETH_RPC'):
        raise ValueError('--l1-run requires L1_ETH_RPC')
    for path in (GETH, BOOTNODE, NODE, TM):
        if not os.access(path, os.X_OK):
            raise ValueError(f'missing {path}; run the build command first')
    check_ports(plan)
    genesis, queue, height = chain(args.l1_run)
    run.mkdir(parents=True, exist_ok=True)
    nodes = plan['nodes']
    mesh = Mesh(regions, rules, args.retry_ms)
    env = {'PATH': os.environ['PATH'], 'HOME': str(run)}
    validators, clients = {}, {}
    with contextlib.ExitStack() as stack:
        lock = stack.enter_context((run/'.lock').open('a'))
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        prepare(run, plan, genesis, queue, height)
        if args.l1_run:
            l1 = os.environ['L1_ETH_RPC']
        else:
            stub = await asyncio.start_server(empty_l1, HOST, 0)
            stack.callback(stub.close)
            l1 = f'http://{HOST}:{stub.sockets[0].getsockname()[1]}'
        try:
            await mesh.start(plan['links'])
            for n in nodes:
                i = n['index']
                clients[f'el{i}'] = spawn(run, f'el{i}', [GETH, '--config', run/f'el{i}.toml',
                    '--datadir', run/f'el{i}', '--networkid', '53077', '--nodiscover', '--nat', 'none',
                    '--ipcdisable', '--netrestrict', '127.0.0.0/8', '--gcmode', 'archive', '--cache', '128',
                    '--miner.gasprice', '0', '--http', '--http.addr', HOST, '--http.port', str(n['rpc']),
                    '--http.api', 'eth,net,web3,txpool,morph', '--authrpc.addr', HOST,
                    '--authrpc.port', str(n['auth']), '--authrpc.jwtsecret', run/'jwt'], env)
            await ready(clients, [n[k] for n in nodes for k in ('rpc', 'auth', 'el')])
            start = max(int(rpc(n['rpc'], 'eth_blockNumber'), 16) for n in nodes)
            logs = []
            for n in nodes:
                i = n['index']
                name = f'node{i}'
                log = stack.enter_context((run/f'{name}.log').open('a+'))
                log.seek(0, 2)
                logs.append(log)
                validators[name] = spawn(run, name, [NODE, '--home', run/name, '--log.format', 'json',
                    '--hotstuff.key', run/name/'config/validator_key.json',
                    '--hotstuff.validators', run/name/'config/validators.json',
                    '--hotstuff.blockTime', f'{args.block_ms}ms', '--hotstuff.timeout', f'{args.timeout_ms}ms',
                    '--l2.eth', f'http://{HOST}:{n["rpc"]}', '--l2.engine', f'http://{HOST}:{n["auth"]}',
                    '--l2.jwt-secret', run/'jwt', '--l1.confirmations', '0', '--sync.startHeight', str(height),
                    '--sync.pollInterval', '1s', '--sync.depositContractAddr', queue],
                    # Validators don't run derivation but the shared CLI validates a beacon URL.
                    dict(env, MORPH_NODE_L1_ETH_RPC=l1, MORPH_NODE_L1_ETH_BEACON_RPC=l1))
            children = {**clients, **validators}
            await ready(children, [n['cl'] for n in nodes])
            await monitor(args, plan, mesh, children, start, logs)
        finally:
            print('stopping simulation', flush=True)
            await stop(validators)
            await stop(clients)
            await mesh.close()


def main():
    args = arguments(sys.argv[1:])
    if args.command == 'build':
        build()
        return
    plan = topology(args)
    regions = [n['region'] for n in plan['nodes']]
    rules = {} if args.direct else read_rules(args, regions)
    if args.command == 'plan':
        print(json.dumps(dict(plan, matrix=rules), indent=2))
        return
    args.run_dir = args.run_dir.resolve()
    os.umask(0o077)
    print(f'run={args.run_dir} regions={regions} mode={"direct" if args.direct else "proxy"}', flush=True)
    async def supervise():
        task = asyncio.current_task()
        loop = asyncio.get_running_loop()
        for sig in (signal.SIGTERM, signal.SIGINT):
            loop.add_signal_handler(sig, task.cancel)
        await up(args, plan, regions, rules)
    asyncio.run(supervise())


if __name__ == '__main__':
    try:
        main()
    except (KeyboardInterrupt, asyncio.CancelledError):
        sys.exit(130)
    except (ValueError, OSError, RuntimeError, subprocess.CalledProcessError, KeyError) as exc:
        sys.exit(f'error: {exc}')

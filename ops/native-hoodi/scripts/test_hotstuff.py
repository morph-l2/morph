"""Offline checks: topology, loss scheduling and real bidirectional loopback traffic."""
import asyncio
import contextlib
import io
import json
from pathlib import Path
import sys
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parent))
try:
    import hotstuff as sim
    from region_proxy import Mesh, REGIONS, matrix, schedule
finally:
    sys.path.pop(0)


class LauncherTest(unittest.TestCase):
    def test_isolated_paths_and_timing(self):
        args = sim.arguments(['up'])
        self.assertEqual((args.block_ms, args.timeout_ms), (10, 1500))
        self.assertEqual(args.run_dir, sim.ROOT/'run/hotstuff-local-4')
        self.assertEqual(sim.arguments(['up', '--block-ms', '0']).block_ms, 0)
        self.assertEqual([sim.GETH, sim.BOOTNODE, sim.NODE, sim.TM],
                         [sim.ROOT/'bin/hotstuff'/name for name in ('geth', 'bootnode', 'morphnode', 'tendermint')])
        for option, value in [('--block-ms', '-1'), ('--timeout-ms', '0'), ('--block-ms', '60001')]:
            with self.assertRaises(SystemExit), contextlib.redirect_stderr(io.StringIO()):
                sim.arguments(['up', option, value])

    def test_ordered_public_validator_files(self):
        plan = sim.topology(sim.arguments(['up', '--nodes', '2']))
        run = Path('/simulation')
        keys = [{'pubkey': '0x' + byte * 32, 'secret_key': 'private'} for byte in ('ff', '01')]
        with contextlib.ExitStack() as stack:
            stack.enter_context(patch.object(Path, 'exists', return_value=False))
            stack.enter_context(patch.object(Path, 'iterdir', return_value=[]))
            stack.enter_context(patch.object(Path, 'mkdir'))
            stack.enter_context(patch.object(Path, 'write_text'))
            stack.enter_context(patch.object(Path, 'read_text', side_effect=map(json.dumps, keys)))
            cmd = stack.enter_context(patch.object(sim.subprocess, 'run'))
            stack.enter_context(patch.object(sim.subprocess, 'check_output', return_value='id'))
            write = stack.enter_context(patch.object(sim, 'write_json'))
            sim.prepare(run, plan, *sim.chain(None))
        expected = {'validators': [{'pubkey': key['pubkey']} for key in keys]}
        for i in range(2):
            cfg = run/f'node{i}/config'
            cmd.assert_any_call([sim.NODE, 'hotstuff-keygen', '--output', cfg/'validator_key.json'],
                                check=True, stdout=sim.subprocess.DEVNULL)
            write.assert_any_call(cfg/'validators.json', expected)


class TopologyTest(unittest.TestCase):
    def test_all_nodes_vote_and_both_meshes_use_proxies(self):
        plan = sim.topology(sim.arguments(['plan', '--nodes', '6', '--regions', 'us-east-1,ap-east-1']))
        self.assertEqual([n['region'] for n in plan['nodes']], ['us-east-1', 'ap-east-1'] * 3)
        self.assertEqual(len(plan['links']), 2 * 6 * 5)
        self.assertEqual(len({link['listen'] for link in plan['links']}), 60)
        for link in plan['links']:
            self.assertNotEqual(link['src'], link['dst'])
            self.assertEqual(link['target'], plan['nodes'][link['dst']][link['layer']])
        direct = sim.topology(sim.arguments(['plan', '--direct']))
        self.assertEqual(len(direct['nodes']), 4)
        self.assertFalse(direct['links'])

    def test_changing_the_validator_set_selects_a_separate_chain(self):
        four = sim.arguments(['up'])
        six = sim.arguments(['up', '--nodes', '6'])
        self.assertNotEqual(four.run_dir, six.run_dir)
        three = sim.arguments(['up', '--regions', 'us-east-1,ap-east-1,us-east-1'])
        self.assertEqual(len(sim.topology(three)['nodes']), 3)
        self.assertEqual(three.run_dir, sim.arguments(['up', '--nodes', '3']).run_dir)
        self.assertNotEqual(four.run_dir, sim.arguments(['up', '--l1-run', 'run/l1']).run_dir)
        with self.assertRaises(ValueError):
            sim.topology(sim.arguments(['plan', '--regions', 'us-east-1,typo']))

    def test_rules_are_directional_and_bounded(self):
        regions = list(REGIONS)
        base = matrix(regions, None, None, 2, {})
        self.assertEqual(len(base), 64)
        self.assertEqual(base['us-east-1:eu-central-1'], {'delay': 38, 'jitter': 4, 'loss': 2})
        key = 'eu-central-1:us-east-1'
        custom = matrix(regions, None, None, 2, {key: {'delay': 200, 'loss': 100}})
        self.assertEqual(custom[key]['delay'], 200)
        self.assertEqual(custom['us-east-1:eu-central-1']['loss'], 2)
        for bad in [{key: {'loss': 101}}, {key: {'loss': -1}}, {key: {'jitter': float('nan')}},
                    {key: {'delay': True}}, {'typo': {}}, {key: {'los': 5}}]:
            with self.assertRaises(ValueError):
                matrix(regions, None, None, 0, bad)

    def test_loss_delays_delivery_and_preserves_order(self):
        rule = {'delay': 30, 'jitter': 0, 'loss': 1}
        # Times in seconds; the second segment of two needs one retry.
        due, count, lost = schedule(1, 0, 2000, rule, 200, iter([.5, .001, .9]).__next__)
        self.assertEqual((count, lost), (2, 1))
        self.assertAlmostEqual(due, 1.23)
        self.assertEqual(schedule(1.01, due, 30, rule, 200, lambda: .9)[0], due)


class MonitorTest(unittest.IsolatedAsyncioTestCase):
    async def test_hotstuff_logs_and_common_height(self):
        args = sim.arguments(['up', '--nodes', '2', '--direct', '--check-blocks', '2'])
        plan = sim.topology(args)
        logs = [io.StringIO(json.dumps(dict(module='hotstuff', _msg='hotstuff started', validatorIndex=i,
                                            validators=2, finalizedBlock=4)) + '\n' +
                            json.dumps(dict(module='hotstuff', _msg='finalized block', number=6+i,
                                            hash='0xabc', view=9+i)) + '\n') for i in range(2)]
        with contextlib.ExitStack() as stack:
            stack.enter_context(patch.object(sim.asyncio, 'sleep'))
            clock = stack.enter_context(patch.object(sim, 'time'))
            clock.monotonic.side_effect = [0, 100]
            stack.enter_context(contextlib.redirect_stdout(io.StringIO()))
            write = stack.enter_context(patch.object(sim, 'write_json'))
            rpc = stack.enter_context(patch.object(sim, 'rpc', return_value={'hash': '0xabc'}))
            await sim.monitor(args, plan, Mesh([], {}, 200), {}, 4, logs)
        self.assertEqual(write.call_args.args[1]['finalized'], [6, 7])
        for node in plan['nodes']:
            rpc.assert_any_call(node['rpc'], 'eth_getBlockByNumber', ['0x6', False])


class ProxyTest(unittest.IsolatedAsyncioTestCase):
    async def test_bidirectional_delay_fifo_partition_and_heal(self):
        async def echo(reader, writer):
            try:
                while data := await reader.read(65536):
                    writer.write(data)
                    await writer.drain()
            finally:
                writer.close()

        server = await asyncio.start_server(echo, '127.0.0.1', 0)
        self.addCleanup(server.close)
        a, b = REGIONS[:2]
        link = dict(src=0, dst=1, layer='cl', listen=0, target=server.sockets[0].getsockname()[1])
        mesh = Mesh([a, b], matrix([a, b], 20, 3, 0, {}), 200)
        await mesh.start([link])
        self.addAsyncCleanup(mesh.close)
        port = mesh.servers[0].sockets[0].getsockname()[1]
        reader, writer = await asyncio.open_connection('127.0.0.1', port)
        self.addCleanup(writer.close)
        payload = bytes(range(256)) * 3000
        start = asyncio.get_running_loop().time()
        writer.write(payload)
        await writer.drain()
        self.assertEqual(await asyncio.wait_for(reader.readexactly(len(payload)), 5), payload)
        self.assertGreaterEqual(asyncio.get_running_loop().time() - start, .032)
        mesh.update(matrix([a, b], 0, 0, 0, {f'{b}:{a}': {'loss': 100}}))
        self.assertEqual(await asyncio.wait_for(reader.read(), 2), b'')
        mesh.update(matrix([a, b], 0, 0, 0, {}))
        reader, writer = await asyncio.open_connection('127.0.0.1', port)
        self.addCleanup(writer.close)
        writer.write(b'tail')
        writer.write_eof()
        self.assertEqual(await asyncio.wait_for(reader.read(), 2), b'tail')


if __name__ == '__main__':
    unittest.main()

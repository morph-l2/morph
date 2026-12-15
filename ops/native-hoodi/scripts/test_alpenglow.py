"""Offline checks: topology, loss scheduling and real bidirectional loopback traffic."""
import asyncio
from pathlib import Path
import sys
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parent))
try:
    import alpenglow as sim
    from region_proxy import Mesh, REGIONS, matrix, schedule
finally:
    sys.path.pop(0)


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

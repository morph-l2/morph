"""Loopback-only WAN simulator for both native Morph P2P meshes (stdlib)."""
import asyncio
import math
import random
from collections import Counter

# One-way delay and uniform jitter, ms. Cross-region pairs from native-multi-region
# be41727a. The order is also the default validator placement.
REGIONS = ('us-east-1', 'eu-central-1', 'ap-northeast-1', 'ap-southeast-1',
           'us-west-2', 'eu-west-1', 'ap-east-1', 'sa-east-1')
# Upper triangle in REGIONS order, including the diagonal.
PAIRS = (
    ((1, .5), (38, 4), (75, 8), (90, 10), (32, 3), (34, 4), (85, 9), (58, 6)),
    ((1, .5), (105, 12), (80, 8), (68, 6), (12, 2), (92, 9), (95, 10)),
    ((1, .5), (32, 3), (52, 5), (102, 11), (24, 3), (132, 14)),
    ((1, .5), (72, 7), (84, 8), (18, 2), (148, 15)),
    ((1, .5), (64, 6), (65, 6), (86, 8)),
    ((1, .5), (96, 10), (90, 9)),
    ((1, .5), (142, 14)),
    ((1, .5),),
)


def matrix(regions, delay, jitter, loss, overrides):
    """Build a fresh matrix, never partially apply a bad update."""
    rules = {}
    for src in regions:
        for dst in regions:
            i, j = sorted((REGIONS.index(src), REGIONS.index(dst)))
            d, jtr = PAIRS[i][j-i]
            rules[f'{src}:{dst}'] = dict(delay=d if delay is None else delay,
                                       jitter=jtr if jitter is None else jitter, loss=loss)
    if not isinstance(overrides, dict):
        raise ValueError('matrix must be a JSON object')
    for key, patch in overrides.items():
        if key not in rules or not isinstance(patch, dict) or patch.keys() - rules[key].keys():
            raise ValueError(f'invalid link or fields: {key}')
        rules[key].update(patch)
    for key, rule in rules.items():
        for field, value in rule.items():
            limit = 100 if field == 'loss' else 60000
            if type(value) not in (int, float) or not 0 <= value <= limit:
                raise ValueError(f'{key}: {field} must be a number in 0..{limit}')
    return rules


def schedule(now, previous, size, rule, retry_ms, draw=random.random):
    """Approximate loss *below* TCP. Never discard bytes of an encrypted stream.

    Virtual segments of one read fly in parallel. Sample geometric retry counts
    in constant time even at high loss. The slowest segment holds up that read
    and subsequent bytes, not preceding writes. 100% is handled as a partition.
    """
    delay = rule['delay']
    if rule['jitter']:
        delay += (2 * draw() - 1) * rule['jitter']
    count = (size + 1459) // 1460
    p = rule['loss'] / 100
    lost = worst = 0
    if p:
        for _ in range(count):
            # P(retries >= n) = p**n. Uniform draws have 53 bits of precision.
            retries = int(math.log(max(draw(), 2**-53)) / math.log(p))
            lost += retries
            worst = max(worst, retries)
    due = now + (max(0, delay) + worst * retry_ms) / 1000
    return max(previous, due), count, lost


class Mesh:
    def __init__(self, regions, rules, retry_ms):
        self.regions, self.rules, self.retry_ms = regions, rules, retry_ms
        self.servers = []
        self.connections = {}
        self.stats = {}

    def key(self, src, dst):
        return f'{self.regions[src]}:{self.regions[dst]}'

    def partitioned(self, src, dst):
        return any(self.rules[self.key(i, j)]['loss'] == 100 for i, j in ((src, dst), (dst, src)))

    def update(self, rules):
        self.rules = rules
        for task, pair in self.connections.items():
            if self.partitioned(*pair):
                task.cancel()

    async def start(self, links):
        for link in links:
            server = await asyncio.start_server(
                lambda r, w, route=link: self.connect(r, w, route), '127.0.0.1', link['listen'])
            self.servers.append(server)

    async def close(self):
        for server in self.servers:
            server.close()
            await server.wait_closed()
        tasks = list(self.connections)
        for task in tasks:
            task.cancel()
        await asyncio.gather(*tasks, return_exceptions=True)

    async def connect(self, reader, writer, link):
        src, dst, layer = link['src'], link['dst'], link['layer']
        task = asyncio.current_task()
        self.connections[task] = (src, dst)
        writers, pipes = [writer], []
        try:
            if self.partitioned(src, dst):
                return
            upstream, out = await asyncio.open_connection('127.0.0.1', link['target'])
            writers.append(out)
            for r, w, i, j in ((reader, out, src, dst), (upstream, writer, dst, src)):
                counter = self.stats.setdefault(f'{layer}:{i}>{j}', Counter())
                pipes.append(asyncio.create_task(self.pipe(r, w, self.key(i, j), counter)))
            await asyncio.gather(*pipes)
        except (OSError, ConnectionError):
            pass  # An endpoint stopped, or the other node has not started yet.
        finally:
            self.connections.pop(task, None)
            for pipe in pipes:
                pipe.cancel()
            for sock in writers:
                sock.close()
            await asyncio.gather(*pipes, return_exceptions=True)

    async def pipe(self, reader, writer, key, stats):
        # Bounded FIFO, one writer per direction. Read ahead during propagation
        # instead of charging the full WAN latency serially for every read.
        queue = asyncio.Queue(maxsize=16)
        clock = asyncio.get_running_loop().time

        async def deliver():
            while True:
                due, data = await queue.get()
                if not data:
                    writer.write_eof()
                    return
                await asyncio.sleep(max(0, due - clock()))
                writer.write(data)
                await writer.drain()
                stats['bytes'] += len(data)

        async def receive():
            due = 0
            while data := await reader.read(65536):
                now = clock()
                due, segments, losses = schedule(now, due, len(data), self.rules[key], self.retry_ms)
                stats.update(reads=1, segments=segments, losses=losses, scheduled_ms=(due-now)*1000)
                await queue.put((due, data))
            await queue.put((due, b''))

        tasks = [asyncio.create_task(fn()) for fn in (receive, deliver)]
        try:
            await asyncio.gather(*tasks)
        finally:
            for task in tasks:
                task.cancel()
            await asyncio.gather(*tasks, return_exceptions=True)

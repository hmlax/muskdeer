import argparse
import asyncio
from pathlib import Path
import sys
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'deploy'))
from lan_proxy import TCPRelay, private_address


class LANRelayTest(unittest.IsolatedAsyncioTestCase):
    async def asyncSetUp(self):
        self.servers = []
        self.relays = []
        self.writers = []

    async def asyncTearDown(self):
        for relay in self.relays:
            await relay.close(grace=0)
        for writer in self.writers:
            writer.close()
        await asyncio.gather(*(w.wait_closed() for w in self.writers), return_exceptions=True)
        for server in self.servers:
            server.close()
            await server.wait_closed()

    async def upstream(self, callback):
        async def accept(reader, writer):
            self.writers.append(writer)
            await callback(reader, writer)
        server = await asyncio.start_server(accept, '127.0.0.1', 0)
        self.servers.append(server)
        return server.sockets[0].getsockname()[1]

    async def relay(self, upstream, maximum=128):
        relay = TCPRelay('127.0.0.1', [(0, upstream)], maximum=maximum)
        await relay.start()
        self.relays.append(relay)
        return relay, relay.servers[0].sockets[0].getsockname()[1]

    async def connect(self, port):
        reader, writer = await asyncio.open_connection('127.0.0.1', port)
        self.writers.append(writer)
        return reader, writer

    async def test_binary_stream_and_half_close_preserve_full_response(self):
        payload = b'GET / HTTP/1.1\r\nAuthorization: Bearer test-token\r\n\r\n' + bytes(range(256)) * 1024

        async def respond(reader, writer):
            received = await reader.read()
            self.assertEqual(received, payload)
            writer.write(received[::-1])
            await writer.drain()
            writer.close()

        target = await self.upstream(respond)
        relay, port = await self.relay(target)
        reader, writer = await self.connect(port)
        writer.write(payload)
        await writer.drain()
        writer.write_eof()
        self.assertEqual(await asyncio.wait_for(reader.read(), 3), payload[::-1])
        await relay.close()
        self.assertFalse(relay.handlers)

    async def test_connection_limit_rejects_excess_without_opening_upstream(self):
        opened = 0

        async def hold(reader, writer):
            nonlocal opened
            opened += 1
            writer.write(b'ready')
            await writer.drain()
            await reader.read()
            writer.close()

        target = await self.upstream(hold)
        relay, port = await self.relay(target, maximum=1)
        first, writer = await self.connect(port)
        self.assertEqual(await asyncio.wait_for(first.readexactly(5), 2), b'ready')
        rejected, _ = await self.connect(port)
        self.assertEqual(await asyncio.wait_for(rejected.read(), 2), b'')
        self.assertEqual(opened, 1)
        self.assertEqual(len(relay.handlers), 1)
        writer.close()

    async def test_unavailable_upstream_closes_connection_and_owned_work(self):
        target = await self.upstream(lambda r, w: asyncio.sleep(0))
        self.servers[-1].close()
        await self.servers[-1].wait_closed()
        relay, port = await self.relay(target)
        with self.assertLogs('lan_proxy', level='WARNING'):
            reader, _ = await self.connect(port)
            self.assertEqual(await asyncio.wait_for(reader.read(), 2), b'')
        await relay.close()
        self.assertFalse(relay.handlers)

    async def test_shutdown_closes_idle_clients_without_leaving_handlers(self):
        async def hold(reader, writer):
            writer.write(b'ready')
            await writer.drain()
            await reader.read()
            writer.close()

        target = await self.upstream(hold)
        relay, port = await self.relay(target)
        reader, _ = await self.connect(port)
        self.assertEqual(await asyncio.wait_for(reader.readexactly(5), 2), b'ready')
        await asyncio.wait_for(relay.close(grace=0), 2)
        self.assertEqual(await asyncio.wait_for(reader.read(), 2), b'')
        self.assertFalse(relay.handlers)

    def test_listener_requires_explicit_private_ipv4(self):
        self.assertEqual(private_address('192.168.1.10'), '192.168.1.10')
        for address in ['0.0.0.0', '127.0.0.1', '8.8.8.8', '::', '224.0.0.1']:
            with self.subTest(address=address), self.assertRaises(argparse.ArgumentTypeError):
                private_address(address)


if __name__ == '__main__':
    unittest.main()

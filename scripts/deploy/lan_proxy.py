#!/usr/bin/env python3
"""Expose the two administration frontends on one explicit LAN address.

Colima's existing loopback forwards remain unchanged. This host process copies
TCP bytes to those forwards; HTTP authentication, cookies and tenant routing
remain owned by the existing frontend and API services.
"""

import argparse
import asyncio
import functools
import ipaddress
import json
import logging
import signal
import socket


LOGGER = logging.getLogger('lan_proxy')
FRONTEND_PORTS = (15888, 15889)


def private_address(value):
    try:
        address = ipaddress.IPv4Address(value)
    except ipaddress.AddressValueError as error:
        raise argparse.ArgumentTypeError('an explicit private IPv4 address is required') from error
    if not address.is_private or address.is_unspecified or address.is_loopback or address.is_multicast:
        raise argparse.ArgumentTypeError('an explicit private LAN address is required')
    return str(address)


class TCPRelay:
    def __init__(self, address, mappings, maximum=128, connect_timeout=5):
        if maximum <= 0 or connect_timeout <= 0:
            raise ValueError('connection limits must be positive')
        self.address = address
        self.mappings = tuple(mappings)
        self.maximum = maximum
        self.connect_timeout = connect_timeout
        self.servers = []
        self.handlers = set()

    async def start(self):
        try:
            for listen_port, upstream_port in self.mappings:
                server = await asyncio.start_server(
                    functools.partial(self._accepted, upstream_port=upstream_port),
                    self.address, listen_port, family=socket.AF_INET, limit=65536, backlog=128,
                )
                self.servers.append(server)
        except BaseException:
            await self.close(grace=0)
            raise

    def _accepted(self, reader, writer, upstream_port):
        # Admission is synchronous on the owning event loop. Excess clients do
        # not create waiting handlers or connections to the upstream service.
        if len(self.handlers) >= self.maximum:
            writer.close()
            return
        task = asyncio.create_task(self._forward(reader, writer, upstream_port))
        self.handlers.add(task)
        task.add_done_callback(functools.partial(self._finished, writer=writer))

    def _finished(self, task, writer):
        # Also close a client if shutdown cancelled its task before it started.
        writer.close()
        self.handlers.discard(task)
        if not task.cancelled() and task.exception() is not None:
            LOGGER.error('relay handler failed (%s)', type(task.exception()).__name__)

    @staticmethod
    async def _pipe(reader, writer):
        while True:
            data = await reader.read(65536)
            if not data:
                if writer.can_write_eof():
                    writer.write_eof()
                    await writer.drain()
                return
            writer.write(data)
            await writer.drain()

    async def _forward(self, reader, writer, upstream_port):
        upstream_writer = None
        pumps = []
        try:
            upstream_reader, upstream_writer = await asyncio.wait_for(
                asyncio.open_connection('127.0.0.1', upstream_port, limit=65536),
                timeout=self.connect_timeout,
            )
            pumps = [
                asyncio.create_task(self._pipe(reader, upstream_writer)),
                asyncio.create_task(self._pipe(upstream_reader, writer)),
            ]
            await asyncio.gather(*pumps)
        except (OSError, asyncio.TimeoutError) as error:
            # Never log request bytes, authentication headers or cookies.
            LOGGER.warning('upstream connection failed (%s)', type(error).__name__)
        finally:
            for task in pumps:
                task.cancel()
            await asyncio.gather(*pumps, return_exceptions=True)
            writers = [writer]
            if upstream_writer is not None:
                writers.append(upstream_writer)
            for stream in writers:
                stream.close()
            try:
                await asyncio.wait_for(
                    asyncio.gather(*(s.wait_closed() for s in writers), return_exceptions=True),
                    timeout=2,
                )
            except asyncio.TimeoutError:
                for stream in writers:
                    stream.transport.abort()

    async def close(self, grace=5):
        for server in self.servers:
            server.close()
        pending = set(self.handlers)
        if pending and grace > 0:
            _, pending = await asyncio.wait(pending, timeout=grace)
        for task in pending:
            task.cancel()
        await asyncio.gather(*tuple(self.handlers), return_exceptions=True)
        self.handlers.clear()
        # Recent Python versions also wait for active transports here. Stop
        # their owning handlers before waiting for the listening servers.
        await asyncio.gather(*(s.wait_closed() for s in self.servers))
        self.servers.clear()


async def run(address, maximum):
    stop = asyncio.Event()
    loop = asyncio.get_running_loop()
    for signum in (signal.SIGINT, signal.SIGTERM):
        loop.add_signal_handler(signum, stop.set)
    relay = TCPRelay(address, [(port, port) for port in FRONTEND_PORTS], maximum=maximum)
    try:
        await relay.start()
        print(json.dumps({'event': 'lan.ready', 'address': address, 'ports': FRONTEND_PORTS}), flush=True)
        await stop.wait()
    finally:
        await relay.close()
        for signum in (signal.SIGINT, signal.SIGTERM):
            loop.remove_signal_handler(signum)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--listen-address', required=True, type=private_address)
    parser.add_argument('--max-connections', type=int, default=128)
    args = parser.parse_args()
    if not 1 <= args.max_connections <= 1024:
        parser.error('max-connections must be between 1 and 1024')
    logging.basicConfig(level=logging.INFO, format='%(levelname)s %(message)s')
    asyncio.run(run(args.listen_address, args.max_connections))


if __name__ == '__main__':
    main()

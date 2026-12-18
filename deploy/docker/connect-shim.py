"""connect-shim.py HOST LISTEN_PORT EDGE_HOST EDGE_PORT: an HTTP CONNECT proxy
for serverd that accepts exactly HOST:443 and pipes it to EDGE_HOST:EDGE_PORT.
Anything else gets 403. It logs nothing. The same shim as the one in
scripts/onion-up.sh, listening on the container network instead of loopback."""
import asyncio
import sys

HOST, LISTEN, EDGE_HOST, EDGE_PORT = sys.argv[1], int(sys.argv[2]), sys.argv[3], int(sys.argv[4])


async def pipe(reader, writer):
    try:
        while data := await reader.read(65536):
            writer.write(data)
            await writer.drain()
        writer.write_eof()
    except (OSError, RuntimeError):
        writer.close()


async def handle(reader, writer):
    edge = None
    try:
        head = await asyncio.wait_for(reader.readuntil(b"\r\n\r\n"), 10)
        if head.split(b"\r\n", 1)[0].split(b" ")[:2] != [b"CONNECT", f"{HOST}:443".encode()]:
            writer.write(b"HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
            await writer.drain()
            return
        edge_reader, edge = await asyncio.open_connection(EDGE_HOST, EDGE_PORT)
        writer.write(b"HTTP/1.1 200 Connection established\r\n\r\n")
        await asyncio.gather(pipe(reader, edge), pipe(edge_reader, writer))
    except (OSError, asyncio.TimeoutError, asyncio.IncompleteReadError, asyncio.LimitOverrunError):
        pass
    finally:
        for w in (edge, writer):
            if w is not None:
                w.close()


async def main():
    server = await asyncio.start_server(handle, "0.0.0.0", LISTEN, limit=8192)
    async with server:
        await server.serve_forever()


asyncio.run(main())

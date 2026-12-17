# TCP proxy that adds a fixed delay to every chunk: simulates a slower database link (default 3 ms each way).
import asyncio, os, sys
LISTEN, TARGET, DELAY = int(sys.argv[1]), sys.argv[2], float(os.environ.get("DELAY_MS", "3")) / 1000
host, port = TARGET.split(":")
async def pipe(r, w):
    try:
        while (d := await r.read(65536)):
            await asyncio.sleep(DELAY); w.write(d); await w.drain()
    except Exception: pass
    finally: w.close()
async def handle(cr, cw):
    sr, sw = await asyncio.open_connection(host, int(port))
    await asyncio.gather(pipe(cr, sw), pipe(sr, cw))
async def main():
    s = await asyncio.start_server(handle, "127.0.0.1", LISTEN); await s.serve_forever()
asyncio.run(main())

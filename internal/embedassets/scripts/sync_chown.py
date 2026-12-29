import subprocess, sys
owner = sys.argv[2]
paths = [p for p in sys.stdin.buffer.read().split(b"\0") if p]
batch = []
batch_bytes = 0
for p in paths:
    if batch and (len(batch) >= 500 or batch_bytes + len(p) + 1 > 32768):
        rc = subprocess.call(["chown", "-h", "--", owner, *batch])
        if rc != 0:
            sys.exit(rc)
        batch = []
        batch_bytes = 0
    batch.append(p)
    batch_bytes += len(p) + 1
if batch:
    rc = subprocess.call(["chown", "-h", "--", owner, *batch])
    if rc != 0:
        sys.exit(rc)
#!/usr/bin/env bash
# Save a PNG screenshot of the (headless) VM screen, e.g. to watch the installer.
# Usage: test/proxmox/screenshot.sh [out.png]   (default /var/tmp/pve/screen.png)
set -euo pipefail
. "$(dirname "$0")/lib.sh"
out=${1:-$PVE_DIR/screen.png}
vm_running || die "VM is not running"
ppm=$PVE_DIR/screen.ppm
vm_monitor "screendump $ppm"
sleep 1
# PPM (P6) -> PNG with the Python standard library only.
python3 -I - "$ppm" "$out" <<'PY'
import struct, sys, zlib
data = open(sys.argv[1], 'rb').read()
fields, pos = [], 0
while len(fields) < 4:  # magic, width, height, maxval
    while data[pos:pos+1].isspace():
        pos += 1
    end = pos
    while not data[end:end+1].isspace():
        end += 1
    fields.append(data[pos:end]); pos = end
pos += 1
w, h = int(fields[1]), int(fields[2])
px = data[pos:pos + w * h * 3]
raw = b''.join(b'\0' + px[y*w*3:(y+1)*w*3] for y in range(h))
def chunk(t, b):
    return struct.pack('>I', len(b)) + t + b + struct.pack('>I', zlib.crc32(t + b) & 0xffffffff)
open(sys.argv[2], 'wb').write(b'\x89PNG\r\n\x1a\n'
    + chunk(b'IHDR', struct.pack('>IIBBBBB', w, h, 8, 2, 0, 0, 0))
    + chunk(b'IDAT', zlib.compress(raw)) + chunk(b'IEND', b''))
PY
rm -f "$ppm"
echo "$out"

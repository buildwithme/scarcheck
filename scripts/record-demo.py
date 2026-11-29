#!/usr/bin/env python3
"""Record cli/demo.sh as an asciicast for docs/assets/demo.gif. No terminal needed.

Usage: SCAR_DEMO_PAUSE=2.2 python3 scripts/record-demo.py demo.cast 96 40 bash cli/demo.sh
Then:  agg --font-family Menlo --font-size 16 --line-height 1.3 --last-frame-duration 6 demo.cast docs/assets/demo.gif
"""
import os, pty, sys, time, json, select, struct, fcntl, termios
out, cols, rows, cmd = sys.argv[1], int(sys.argv[2]), int(sys.argv[3]), sys.argv[4:]
pid, fd = pty.fork()
if pid == 0:
    os.environ.update(TERM="xterm-256color", COLUMNS=str(cols), LINES=str(rows))
    os.execvp(cmd[0], cmd)
fcntl.ioctl(fd, termios.TIOCSWINSZ, struct.pack("HHHH", rows, cols, 0, 0))
t0 = time.time(); ev = []
while True:
    r, _, _ = select.select([fd], [], [], 0.5)
    if fd in r:
        try: b = os.read(fd, 4096)
        except OSError: break
        if not b: break
        ev.append([round(time.time()-t0, 3), "o", b.decode("utf-8", "replace")])
    elif os.waitpid(pid, os.WNOHANG)[0]: break
with open(out, "w") as f:
    f.write(json.dumps({"version": 2, "width": cols, "height": rows, "env": {"TERM": "xterm-256color"}}) + "\n")
    for e in ev: f.write(json.dumps(e) + "\n")

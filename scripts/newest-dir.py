#!/usr/bin/env python3
"""Print the path of the newest-looking versioned subdirectory."""
import os
import sys

if len(sys.argv) != 2:
    sys.exit(2)
root = sys.argv[1]
if not os.path.isdir(root):
    sys.exit(0)
names = [n for n in os.listdir(root) if os.path.isdir(os.path.join(root, n))]
if not names:
    sys.exit(0)

def key(name):
    parts = []
    for p in name.replace("-", ".").split("."):
        if p.isdigit():
            parts.append((0, int(p)))
        else:
            parts.append((1, p))
    return parts

print(os.path.join(root, max(names, key=key)))

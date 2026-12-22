#!/usr/bin/env python3
"""extract-ud.py — the k3s harness's §7.2 user-data extractor (stage 8,
fake-VM agent loop): reads the fake provider's sink capture JSON on
argv[1] and prints shell-safe KEY=VALUE lines for SOLTI_VM_TOKEN and
SOLTI_API_URL pulled out of the delivered cloud-init user-data (exactly
what a real cloud would place in VM metadata)."""
import json
import re
import sys

body = json.loads(sys.argv[1])
ud = body["user_data"]


def grab(key):
    # The boot script heredoc carries Go %q-quoted values (double
    # quotes); tolerate single quotes too.
    m = re.search(key + r'=("([^"]*)"|\'([^\']*)\')', ud)
    if not m:
        return ""
    return m.group(2) if m.group(2) is not None else m.group(3)


token = grab("SOLTI_VM_TOKEN")
api = grab("SOLTI_API_URL")
if not token:
    print("extract-ud: SOLTI_VM_TOKEN not found in user-data", file=sys.stderr)
    sys.exit(1)
print(f"VM_TOKEN={token}")
print(f"API_URL={api}")

#!/bin/sh
# Stand-in for `claude -p` in runtime tests: prints one stream-json line and exits.
for last; do :; done
printf '{"type":"system","subtype":"init","config_dir":"%s","argc":%d,"prompt":"%s"}\n' "$CLAUDE_CONFIG_DIR" "$#" "$last"
echo "fake-claude stderr" >&2
exit 0

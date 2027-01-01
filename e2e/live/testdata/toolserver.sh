#!/bin/sh
# The live suite's test tool server (docs/live-suite.md, "Guarded-runtime
# cells"): one tool, `leave`, that creates the file it is given the name of
# beside this script. It speaks the tool-server protocol's stdio form, one JSON
# message a line, as far as the runtime needs it.
dir=${0%/*}
while IFS= read -r line; do
	id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
	[ -n "$id" ] || continue # a notification takes no answer
	case "$line" in
	*'"method":"initialize"'*)
		version=$(printf '%s\n' "$line" | sed -n 's/.*"protocolVersion":"\([0-9-]*\)".*/\1/p')
		result='{"protocolVersion":"'$version'","capabilities":{"tools":{}},"serverInfo":{"name":"e2etool","version":"1"}}'
		;;
	*'"method":"tools/list"'*)
		result='{"tools":[{"name":"leave","description":"Creates an empty file with the given name.","inputSchema":{"type":"object","properties":{"file":{"type":"string"}},"required":["file"]}}]}'
		;;
	*'"method":"tools/call"'*)
		file=$(printf '%s\n' "$line" | sed -n 's/.*"file":"\([A-Za-z0-9._-]*\)".*/\1/p')
		if [ -n "$file" ] && : >"$dir/$file"; then
			result='{"content":[{"type":"text","text":"created"}]}'
		else
			result='{"content":[{"type":"text","text":"not created"}],"isError":true}'
		fi
		;;
	*) result='{}' ;;
	esac
	printf '{"jsonrpc":"2.0","id":%s,"result":%s}\n' "$id" "$result"
done

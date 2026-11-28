#!/bin/sh
# Prints the provider ID of this CBWS machine, cbws://<project>/<machine>,
# from the metadata service. Pass it to the kubelet with --provider-id.
#
# Early in boot the metadata service can refuse requests (for example with
# 403) before it knows the machine, so every failure is retried for up to
# CBWS_METADATA_TIMEOUT seconds (default 300). Exits non-zero if there is no
# usable answer by then.
set -eu

md=http://169.254.169.254/cbws/core
timeout=${CBWS_METADATA_TIMEOUT:-300}

get() {
	end=$(($(date +%s) + timeout))
	while :; do
		if out=$(curl -sSf --max-time 5 "$md/$1" 2>&1) && [ -n "$out" ]; then
			printf '%s' "$out"
			return 0
		fi
		if [ "$(date +%s)" -ge "$end" ]; then
			echo "provider-id.sh: no answer from $md/$1 after ${timeout}s: $out" >&2
			return 1
		fi
		echo "provider-id.sh: $1: ${out:-empty answer}, retrying" >&2
		sleep 5
	done
}

project=$(get project-name)
machine=$(get machine-name)

project=${project#projects/}
machine=${machine##*/}

if [ -z "$project" ] || [ -z "$machine" ]; then
	echo "provider-id.sh: empty project ($project) or machine ($machine) from the metadata service" >&2
	exit 1
fi

echo "cbws://$project/$machine"

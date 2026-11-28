#!/bin/sh
# Prints the provider ID of this CBWS machine, cbws://<project>/<machine>,
# from the metadata service. Pass it to the kubelet with --provider-id.
# Exits non-zero if the metadata service gives no answer.
set -eu

md=http://169.254.169.254/cbws/core

project=$(curl -sSf --retry 10 --retry-connrefused --max-time 5 "$md/project-name")
machine=$(curl -sSf --retry 10 --retry-connrefused --max-time 5 "$md/machine-name")

project=${project#projects/}
machine=${machine##*/}

if [ -z "$project" ] || [ -z "$machine" ]; then
	echo "provider-id.sh: empty project ($project) or machine ($machine) from the metadata service" >&2
	exit 1
fi

echo "cbws://$project/$machine"

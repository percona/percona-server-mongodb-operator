#!/usr/bin/env bash
set -euo pipefail

validate_alm_examples() {
	local directory="$1"
	local csv errors

	csv="$(find "${directory}/manifests" -maxdepth 1 -type f -name '*.clusterserviceversion.yaml' | head -n 1)"
	[[ -n $csv ]] || {
		echo "ERROR: no CSV found in ${directory}/manifests" >&2
		return 1
	}

	# OpenShift Console Form view initializes optional sub-objects that contain a
	# required boolean (e.g. enabled: false) without filling other required fields.
	errors="$(
		yq eval -r '.metadata.annotations["alm-examples"]' "$csv" \
			| jq -r --slurpfile crds <(yq eval-all -o=json '[.]' "${directory}"/manifests/*.crd.yaml) '
				def check($schema; $obj; $path):
					($schema.properties // {}) as $props
					| ($schema.required // []) as $req
					| (
						if ($req | length) > 0 and ($path | startswith("spec.")) then
							if (($req | any($props[.].type == "boolean")) and ($req | any($props[.].type != "boolean"))) then
								if ($obj | type) != "object" then
									"missing object \($path) (required: \($req | join(", ")))"
								else
									($req | map(select(. as $k | ($obj | has($k) | not)))) as $missing
									| if ($missing | length) > 0 then
										"missing required fields in \($path): \($missing | join(", "))"
									else empty end
								end
							else empty end
						else empty end
					),
					(
						if ($obj | type) == "object" then
							$props | to_entries[] | .key as $k | .value as $v
							| (if $path == "" then $k else "\($path).\($k)" end) as $next
							| if $v.type == "array" then
								if ($obj[$k] | type) == "array" then
									$obj[$k] | to_entries[] | check($v.items // {}; .value; "\($next)[\(.key)]")
								else empty end
							else
								check($v; $obj[$k]; $next)
							end
						else empty end
					);

				($crds[0] | map({(.spec.names.kind): (.spec.versions[] | select(.storage == true) | .schema.openAPIV3Schema)}) | add) as $schemas
				| .[]
				| .kind as $kind
				| select($schemas[$kind] != null)
				| check($schemas[$kind]; .; "")
				| "  - \($kind): \(.)"
			'
	)"

	if [[ -n $errors ]]; then
		echo "ERROR: alm-examples in ${csv} has fields that fail OpenShift Form view validation:" >&2
		echo "$errors" >&2
		return 1
	fi
}

validate_bundle_directory() {
	local directory="$1"

	operator-sdk bundle validate "${directory}" --select-optional='suite=operatorframework'
	validate_alm_examples "${directory}"
}

validate_bundle_directory "$@"

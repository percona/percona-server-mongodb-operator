#!/bin/bash
# shellcheck disable=SC2153

# mongodb-log-retention.sh is a helper for archives of LOG_PATH that:
# - removes archives once their age in complete days exceeds DAYS
# - removes the oldest archives when their count exceeds MAX_COUNT
# - caps uncompressed archives larger than MAX_FILE_KIB KiB to their latest complete lines
# - compresses the rotated logs with gzip.

set -o errexit
set -o pipefail

export LC_ALL=C

validate_environment() {
	local variable
	for variable in LOG_PATH MAX_FILE_KIB MAX_COUNT DAYS; do
		if [[ -z ${!variable} ]]; then
			echo "ERROR: ${variable} must be set" >&2
			exit 1
		fi
	done

	# Limit the input length so converting KiB to bytes cannot overflow.
	local limit_pattern='^(0|[1-9][0-9]{0,11})$'
	for variable in MAX_FILE_KIB MAX_COUNT DAYS; do
		if [[ ! ${!variable} =~ ${limit_pattern} ]]; then
			echo "ERROR: ${variable} must be a nonnegative integer of at most 12 digits, without leading zeros" >&2
			exit 1
		fi
	done
	if ((MAX_FILE_KIB == 0)); then
		echo 'ERROR: MAX_FILE_KIB must be positive' >&2
		exit 1
	fi

	local log_directory
	log_directory=$(dirname "${LOG_PATH}")
	if [[ ! -d ${log_directory} ]]; then
		echo "ERROR: log directory does not exist: ${log_directory}" >&2
		exit 1
	fi
}

prune_expired_archives() {
	local log_path="$1"
	local days="$2"
	local log_directory log_name
	log_directory=$(dirname "${log_path}")
	log_name=$(basename "${log_path}")

	find "${log_directory}" -type f -name "${log_name}.*" -mtime "+${days}" \
		-exec printf 'Pruned expired MongoDB archive: %s\n' {} \; -delete
}

add_archive_in_timestamp_order() {
	local path="$1"
	local size_bytes="$2"
	local timestamp="$3"
	local position=${#archive_paths[@]}
	local previous_position

	while ((position > 0)); do
		previous_position=$((position - 1))
		if [[ ! ${timestamp} < ${archive_timestamps[previous_position]} ]]; then
			break
		fi
		archive_paths[position]=${archive_paths[previous_position]}
		archive_sizes[position]=${archive_sizes[previous_position]}
		archive_timestamps[position]=${archive_timestamps[previous_position]}
		position="${previous_position}"
	done

	archive_paths[position]="${path}"
	archive_sizes[position]="${size_bytes}"
	archive_timestamps[position]="${timestamp}"
}

collect_archives() {
	local log_path="$1"
	local path suffix timestamp size_bytes
	local timestamp_pattern='^([0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}-[0-9]{2}-[0-9]{2}(\.[0-9]+)?Z?)(\.gz)?$'
	archive_paths=()
	archive_sizes=()
	archive_timestamps=()

	for path in "${log_path}".*; do
		if [[ ! -f ${path} || -L ${path} ]]; then
			continue
		fi

		suffix=${path#"${log_path}".}
		if [[ ! ${suffix} =~ ${timestamp_pattern} ]]; then
			continue
		fi

		timestamp=${BASH_REMATCH[1]}
		timestamp=${timestamp%Z}
		size_bytes=$(wc -c <"${path}")
		add_archive_in_timestamp_order "${path}" "${size_bytes}" "${timestamp}"
	done
}

# Replace the archive only after its capped contents have been written.
cap_archive() (
	local path="$1"
	local max_file_bytes="$2"
	local cap_directory capped_file
	umask 077
	cap_directory=$(mktemp -d "$(dirname "${path}")/.mongodb-log-cap.XXXXXX")
	trap 'rm -rf -- "${cap_directory}"' EXIT

	# Include one preceding byte, then discard the first line. If that byte
	# is a newline, the retained window already starts at a line boundary.
	capped_file="${cap_directory}/tail"
	tail -c "$((max_file_bytes + 1))" "${path}" | sed '1d' >"${capped_file}"

	if (($(wc -c <"${capped_file}") > max_file_bytes)); then
		echo "ERROR: capped archive exceeds MAX_FILE_KIB: ${path}" >&2
		exit 1
	fi
	touch -r "${path}" "${capped_file}"
	mv -f -- "${capped_file}" "${path}"
	printf 'Capped MongoDB archive: %s (limit: %s bytes)\n' "${path}" "${max_file_bytes}"
)

compress_archives() {
	local max_file_bytes="$1"
	local index path
	for ((index = 0; index < ${#archive_paths[@]}; index++)); do
		path="${archive_paths[index]}"
		if [[ ${path} == *.gz ]]; then
			continue
		fi
		if [[ -e ${path}.gz || -L ${path}.gz ]]; then
			echo "ERROR: compressed archive already exists: ${path}.gz" >&2
			exit 1
		fi
		if ((archive_sizes[index] > max_file_bytes)); then
			cap_archive "${path}" "${max_file_bytes}"
		fi
		gzip -n "${path}"
		printf 'Compressed MongoDB archive: %s.gz\n' "${path}"
	done
}

prune_archives() {
	local max_count="$1"
	local remaining_count=${#archive_paths[@]}
	local index

	for ((index = 0; index < ${#archive_paths[@]}; index++)); do
		if ((remaining_count <= max_count)); then
			break
		fi

		rm -- "${archive_paths[index]}"
		printf 'Pruned MongoDB archive: %s (%s bytes)\n' "${archive_paths[index]}" "${archive_sizes[index]}"
		remaining_count=$((remaining_count - 1))
	done
}

main() {
	validate_environment
	local max_file_bytes
	max_file_bytes=$((MAX_FILE_KIB * 1024))

	prune_expired_archives "${LOG_PATH}" "${DAYS}"
	collect_archives "${LOG_PATH}"
	prune_archives "${MAX_COUNT}"
	collect_archives "${LOG_PATH}"
	compress_archives "${max_file_bytes}"
}

main

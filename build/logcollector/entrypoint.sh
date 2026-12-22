#!/bin/bash
set -e

export PATH="$PATH:/opt/fluent-bit/bin"

LOGROTATE_SCHEDULE="${LOGROTATE_SCHEDULE:-0 * * * *}"

run_cron() {
	local schedule="$1"
	local cmd="$2"

	if [ -f /usr/bin/supercronic ]; then
        printf '%s %s\n' "$schedule" "$cmd" > /tmp/crontab
        exec supercronic /tmp/crontab
    else
        exec go-cron "$schedule" sh -c "$cmd"
    fi
}

is_logrotate_config_invalid() {
	local config_file="$1"
	if [ -z "$config_file" ] || [ ! -f "$config_file" ]; then
		return 1
	fi
	# Specifying -d runs in debug mode, so even in case of errors, it will exit with 0.
	# We need to check the output for "error" but skip those lines that are related to the missing logrotate.status file.
	# Filter out logrotate.status lines first, then check for remaining errors
	(
		set +e
		logrotate -d "$config_file" 2>&1 | grep -v "logrotate.status" | grep -qi "error"
	)
	return $?
}

# logrotate refuses to start when the current UID has no passwd entry. Add one
# only when it is missing: the runtime may have added it already (CRI-O does on
# OpenShift).
ensure_uid_in_passwd() {
	if id -un >/dev/null 2>&1; then
		return 0
	fi

	if [[ -w /etc/passwd ]]; then
		sed -e "s^x:1001:^x:$EUID:^" /etc/passwd >/tmp/passwd
		cat /tmp/passwd >/etc/passwd
		rm -f /tmp/passwd
		return 0
	fi

	# With readOnlyRootFilesystem /etc/passwd can't be written. nss_wrapper
	# serves passwd and group from files in the writable /tmp instead, for this
	# process and every child, logrotate included.
	local nss_wrapper
	for nss_wrapper in /usr/lib64/libnss_wrapper.so /usr/lib/libnss_wrapper.so; do
		[[ -e $nss_wrapper ]] || continue

		NSS_WRAPPER_PASSWD=$(mktemp /tmp/passwd.XXXXXX)
		NSS_WRAPPER_GROUP=$(mktemp /tmp/group.XXXXXX)
		cat /etc/passwd >"$NSS_WRAPPER_PASSWD"
		echo "logcollector:x:$EUID:$(id -g):logcollector:/tmp:/sbin/nologin" >>"$NSS_WRAPPER_PASSWD"
		cat /etc/group >"$NSS_WRAPPER_GROUP"
		export NSS_WRAPPER_PASSWD NSS_WRAPPER_GROUP
		export LD_PRELOAD="${LD_PRELOAD:+$LD_PRELOAD:}$nss_wrapper"
		return 0
	done

	echo "ERROR: UID $EUID has no entry in /etc/passwd, /etc/passwd is read-only and the image has no nss_wrapper, logrotate can't run." >&2
	echo "ERROR: Run the container as UID 1001 or let the container runtime add the UID to /etc/passwd." >&2
	exit 1
}

run_logrotate() {
	local logrotate_status_file="/data/db/logs/logrotate.status"
	local logrotate_conf_file="/opt/percona/logcollector/logrotate/logrotate.conf"
	local logrotate_additional_conf_files=()
	local conf_d_dir="/opt/percona/logcollector/logrotate/conf.d"

	ensure_uid_in_passwd

	# Check if mongodb.conf exists and validate it
	if [ -f "$conf_d_dir/mongodb.conf" ]; then
		logrotate_conf_file="$conf_d_dir/mongodb.conf"
		if is_logrotate_config_invalid "$logrotate_conf_file"; then
			echo "ERROR: Logrotate configuration is invalid, fallback to default configuration"
			logrotate_conf_file="/opt/percona/logcollector/logrotate/logrotate.conf"
		fi
	fi

	# Process all .conf files in conf.d directory (excluding mongodb.conf which is already handled)
	if [ -d "$conf_d_dir" ]; then
		for conf_file in "$conf_d_dir"/*.conf; do
			# Check if glob matched any files (if no .conf files exist, the glob returns itself)
			[ -f "$conf_file" ] || continue
			# Skip mongodb.conf as it's already processed above
			[ "$(basename "$conf_file")" = "mongodb.conf" ] && continue
			if is_logrotate_config_invalid "$conf_file"; then
				echo "ERROR: Logrotate configuration file $conf_file is invalid, it will be ignored"
			else
				logrotate_additional_conf_files+=("$conf_file")
			fi
		done
	fi

	local logrotate_cmd="logrotate -s \"$logrotate_status_file\" \"$logrotate_conf_file\""
	for additional_conf in "${logrotate_additional_conf_files[@]}"; do
		logrotate_cmd="$logrotate_cmd \"$additional_conf\""
	done

	set -o xtrace
	run_cron "$LOGROTATE_SCHEDULE" "$logrotate_cmd"
}

run_fluentbit() {
	local fluentbit_opt=(-c /opt/percona/logcollector/fluentbit/fluentbit.conf)
	mkdir -p /tmp/fluentbit/custom
	set +e
	local fluentbit_conf_dir="/opt/percona/logcollector/fluentbit/custom"
	for conf_file in $fluentbit_conf_dir/*.conf; do
		[ -f "$conf_file" ] || continue
		if ! fluent-bit --dry-run -c "$conf_file" >/dev/null 2>&1; then
			echo "ERROR: Fluentbit configuration file $conf_file is invalid, it will be ignored"
		else
			cp "$conf_file" /tmp/fluentbit/custom/
		fi
	done
	touch /tmp/fluentbit/custom/default.conf || true

	set -e
	set -o xtrace
	exec "$@" "${fluentbit_opt[@]}"
}

case "$1" in
	logrotate)
		run_logrotate
		;;
	fluent-bit)
		run_fluentbit "$@"
		;;
	*)
		echo "Invalid argument: $1"
		exit 1
		;;
esac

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

run_logrotate() {
	local logrotate_status_file="/data/db/logs/logrotate.status"
	local logrotate_conf_file="/opt/percona/logcollector/logrotate/logrotate.conf"
	local logrotate_additional_conf_files=()
	local conf_d_dir="/opt/percona/logcollector/logrotate/conf.d"

	# Ensure logrotate can run with current UID
	if [[ $EUID != 1001 ]]; then
		# logrotate requires UID in /etc/passwd
		sed -e "s^x:1001:^x:$EUID:^" /etc/passwd >/tmp/passwd
		cat /tmp/passwd >/etc/passwd
		rm -rf /tmp/passwd
	fi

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

# fluent-bit exits when it can't use a database. On the log volume a bad one would
# stop it on every start, so remove it: the cost is reading the current log again.
remove_unusable_fluentbit_dbs() {
	local db file usable
	for db in "$FLB_DB_DIR"/flb_*_"$FLB_DB_VER".db; do
		[[ -s $db ]] || continue
		usable=true
		[[ $(head -c 15 "$db" 2>/dev/null) == "SQLite format 3" ]] || usable=false
		for file in "$db" "$db-wal" "$db-shm"; do
			[[ ! -e $file || -w $file ]] || usable=false
		done
		if [[ $usable == false ]]; then
			echo "WARNING: $db is not usable, removing it" >&2
			rm -f "$db" "$db-wal" "$db-shm" || true
		fi
	done
}

# The operator sets FLB_DB_DIR to a directory on the log volume from crVersion
# 1.26.0. If the fluent-bit tail databases are lost with the container, fluent-bit
# reads the logs from the start and duplicates every line.
set_fluentbit_db_env() {
	# One database per major version. Within a major version fluent-bit adds the
	# columns that an older database lacks, so an update keeps the positions.
	FLB_DB_VER="$(fluent-bit --version 2>/dev/null | grep -oE 'v[0-9]+' | head -1)" || true
	FLB_DB_VER="${FLB_DB_VER:-v0}"

	if [[ -n ${FLB_DB_DIR:-} ]]; then
		# This container can start before mongod creates the log directory. Keep it
		# group writable, so that mongod can use it when it runs as another UID.
		(umask 002 && mkdir -p "$FLB_DB_DIR") || true
		remove_unusable_fluentbit_dbs

		# A new database needs some free space.
		if ! head -c 65536 /dev/zero 2>/dev/null >"$FLB_DB_DIR/.write-test"; then
			echo "WARNING: can't write to $FLB_DB_DIR, log positions will be lost on restart" >&2
			rm -f "$FLB_DB_DIR/.write-test" || true
			FLB_DB_DIR=/tmp
		else
			rm -f "$FLB_DB_DIR/.write-test"
		fi
	fi
	export FLB_DB_DIR="${FLB_DB_DIR:-/tmp}" FLB_DB_VER
}

run_fluentbit() {
	local fluentbit_opt=(-c /opt/percona/logcollector/fluentbit/fluentbit.conf)
	mkdir -p /tmp/fluentbit/custom
	set_fluentbit_db_env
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

#!/bin/sh
set -e

DB_FOLDER="${SUI_DB_FOLDER:-/app/db}"
DB_PATH="${DB_FOLDER}/s-ui.db"

# The binary resolves the backend (explicit environment > database env file >
# SQLite), so the container uses exactly the same selection as the service and
# the CLI, including SUI_DB_ENV_FILE overrides and case-insensitive values.
db_kind=""
if ! db_kind=$(./sui dbtype); then
	echo "entrypoint: cannot resolve the database configuration; refusing to start" >&2
	exit 1
fi

if [ "$db_kind" = "postgres" ]; then
	# Ask the binary before touching anything: 0 = fresh, 1 = already
	# initialised, anything else must stop the container rather than let the
	# application create the default admin account on an unknown database.
	probe_rc=0
	./sui admin -fresh || probe_rc=$?
	case "$probe_rc" in
	0)
		admin_login="admin-$(head -c 4 /dev/urandom | od -An -tx1 | tr -d ' \n')"
		admin_password="$(head -c 16 /dev/urandom | od -An -tx1 | tr -d ' \n')"
		./sui admin -username "$admin_login" -password "$admin_password" >/dev/null
		./sui migrate
		echo "s-ui first start: generated panel admin credentials (shown once):"
		echo "  username: ${admin_login}"
		echo "  password: ${admin_password}"
		;;
	1)
		./sui migrate
		;;
	*)
		echo "entrypoint: cannot inspect the PostgreSQL database; refusing to start" >&2
		exit 1
		;;
	esac
elif [ -f "$DB_PATH" ]; then
	./sui migrate
fi

# Run unprivileged when the operator asks for it.
#
# The default stays root because a TUN inbound needs CAP_NET_ADMIN in the
# process's permitted set and a panel port below 1024 needs
# CAP_NET_BIND_SERVICE; neither survives dropping to an ordinary user, so
# making this the default would break those deployments with no warning.
#
# With SUI_UID set, the data directory is handed over first -- it is normally a
# volume owned by root, and a panel that cannot write its own database is worse
# than one running with more privilege than it needs.
if [ -n "$SUI_UID" ]; then
	SUI_GID="${SUI_GID:-$SUI_UID}"
	if [ "$(id -u)" != "0" ]; then
		echo "entrypoint: SUI_UID is set but this container is not running as root; ignoring" >&2
	else
		mkdir -p "$DB_FOLDER"
		chown -R "${SUI_UID}:${SUI_GID}" "$DB_FOLDER" /app/sui /app/libcronet.so 2>/dev/null || true
		echo "entrypoint: dropping to uid ${SUI_UID}:${SUI_GID}"
		exec su-exec "${SUI_UID}:${SUI_GID}" ./sui
	fi
fi

exec ./sui

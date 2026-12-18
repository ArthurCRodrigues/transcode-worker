#!/bin/sh
# Package pre-remove (deb, rpm, apk): stop and disable the service on removal,
# but leave it alone during an upgrade. Config, state and the service user are
# kept, so reinstalling picks up where it left off.
set -e

# deb passes "remove" or "upgrade"; rpm passes 0 (erase) or 1 (upgrade);
# apk only runs this on removal.
case "${1:-remove}" in
upgrade | failed-upgrade | 1)
	exit 0
	;;
esac

if [ -d /run/systemd/system ]; then
	systemctl disable --now transcode-worker.service >/dev/null 2>&1 || true
fi

exit 0

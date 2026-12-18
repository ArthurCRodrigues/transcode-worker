#!/bin/sh
# Package post-install (deb, rpm, apk): create the service account, fix config
# permissions and reload systemd. Safe to run more than once (upgrades).
set -e

NAME=transcode-worker
HOME_DIR=/var/lib/transcode-worker
CONFIG=/etc/transcode-worker/config.yml

has_user() { grep -q "^$1:" /etc/passwd; }
has_group() { grep -q "^$1:" /etc/group; }

nologin=/sbin/nologin
for candidate in /usr/sbin/nologin /sbin/nologin /usr/bin/nologin; do
	if [ -x "$candidate" ]; then
		nologin=$candidate
		break
	fi
done

if ! has_group "$NAME"; then
	if command -v groupadd >/dev/null 2>&1; then
		groupadd --system "$NAME"
	else # Alpine / BusyBox
		addgroup -S "$NAME"
	fi
fi

if ! has_user "$NAME"; then
	if command -v useradd >/dev/null 2>&1; then
		useradd --system --gid "$NAME" --home-dir "$HOME_DIR" --no-create-home \
			--shell "$nologin" --comment "transcode-worker service" "$NAME"
	else # Alpine / BusyBox
		adduser -S -D -H -h "$HOME_DIR" -s "$nologin" -G "$NAME" -g "transcode-worker service" "$NAME"
	fi
fi

# Hardware encoders: VAAPI needs "render" (/dev/dri/renderD*), V4L2 M2M on the
# Raspberry Pi needs "video" (/dev/video*).
for group in video render; do
	if has_group "$group"; then
		if command -v usermod >/dev/null 2>&1; then
			usermod -a -G "$group" "$NAME" || true
		else
			addgroup "$NAME" "$group" 2>/dev/null || true
		fi
	fi
done

# The config may hold auth_token: readable by root and the service only.
if [ -f "$CONFIG" ]; then
	chgrp "$NAME" "$CONFIG" || true
	chmod 0640 "$CONFIG" || true
fi

if [ -d /run/systemd/system ]; then
	systemctl daemon-reload || true
	# On upgrade, move a running worker onto the new binary (no-op otherwise).
	systemctl try-restart "$NAME.service" || true
	if ! systemctl is-enabled --quiet "$NAME.service" 2>/dev/null; then
		cat <<EOF

transcode-worker is installed. To finish:
  1. Set orchestrator_url and nas_mount_path:   sudoedit $CONFIG
  2. Make sure user '$NAME' can read and write the NAS share
     (see docs/setup/linux.md, "NAS permissions").
  3. Start it now and at every boot:              sudo systemctl enable --now $NAME
  4. Check everything as the service user:
       sudo -u $NAME $NAME check --config $CONFIG

EOF
	fi
else
	cat <<EOF

transcode-worker is installed. This system does not run systemd; edit
$CONFIG, then run: sudo $NAME service install && sudo $NAME service start

EOF
fi

exit 0

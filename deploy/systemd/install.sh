#!/bin/sh
# Instalacion en el host Debian (como root), desde deploy/systemd/
set -eu
install -m 0755 platform-op-run platform-refresh-images /usr/local/sbin/
install -m 0644 platform-op@.path platform-op@.service \
  platform-backup.service platform-refresh-images.service platform-restore-test.service /etc/systemd/system/
install -m 0644 platform-ops.tmpfiles.conf /etc/tmpfiles.d/platform-ops.conf
systemd-tmpfiles --create
systemctl daemon-reload
for op in docker-prune reboot shutdown refresh-images run-backup restore-test; do
  systemctl enable --now "platform-op@$op.path"
done

#!/bin/sh
# Valida las unidades de deploy/systemd con systemd-analyze en debian:12 (stubs para los ExecStart).
# Uso: docker run --rm -v "$PWD/deploy/systemd:/u:ro" -v "$PWD/scripts:/s:ro" debian:12 sh /s/verify-systemd.sh
set -eu
apt-get update -qq >/dev/null
apt-get install -y -qq systemd >/dev/null 2>&1
mkdir -p /srv/platform/platform/backup /etc/platform /usr/local/sbin /etc/systemd/system
for s in backup restore-test; do printf '#!/bin/sh\n' > /srv/platform/platform/backup/$s.sh; chmod +x /srv/platform/platform/backup/$s.sh; done
cp /u/platform-op-run /u/platform-refresh-images /usr/local/sbin/
chmod +x /usr/local/sbin/*
touch /etc/platform/restic.env /etc/platform/platform.env
cp /u/*.service /u/*.path /etc/systemd/system/
chmod 0644 /etc/systemd/system/*.service /etc/systemd/system/*.path
printf '[Service]\nExecStart=/bin/true\n' > /etc/systemd/system/docker.service   # stub: Docker no esta en la imagen
bash -n /u/platform-refresh-images && echo "bash -n OK"
sh -n /u/platform-op-run && sh -n /u/install.sh && echo "sh -n OK"
cd /etc/systemd/system
systemd-analyze verify platform-backup.service platform-refresh-images.service platform-restore-test.service \
  platform-op@run-backup.service platform-op@run-backup.path platform-op@refresh-images.path platform-op@restore-test.service
echo "systemd-analyze verify: exit $?"

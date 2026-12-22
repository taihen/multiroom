#!/bin/sh
set -e
if ! getent passwd multiroom >/dev/null; then
    useradd --system --no-create-home --shell /usr/sbin/nologin multiroom
fi
sysctl --system >/dev/null 2>&1 || true
systemctl daemon-reload >/dev/null 2>&1 || true
echo "multiroom installed. Edit /etc/multiroom/config.yaml then: systemctl enable --now multiroom"

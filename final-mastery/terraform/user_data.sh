#!/bin/bash
# Boot script for each EC2 instance: fetch the Go binary from S3 and run it under systemd.
set -euxo pipefail

mkdir -p /opt/albumstore /var/lib/albumstore/staging
aws s3 cp s3://${bucket}/_deploy/server /opt/albumstore/server --region ${region}
chmod +x /opt/albumstore/server

cat > /etc/sysctl.d/90-albumstore.conf <<'EOF'
net.core.somaxconn = 4096
net.ipv4.tcp_max_syn_backlog = 4096
net.ipv4.ip_local_port_range = 10000 65000
EOF
sysctl --system

cat > /etc/systemd/system/albumstore.service <<'EOF'
[Unit]
Description=Album Store API
After=network-online.target
Wants=network-online.target

[Service]
ExecStart=/opt/albumstore/server
Restart=always
RestartSec=1
LimitNOFILE=1048576
Environment=PORT=8080
Environment=AWS_REGION=${region}
Environment=BUCKET=${bucket}
Environment=ALBUMS_TABLE=${albums}
Environment=PHOTOS_TABLE=${photos}
Environment=COUNTERS_TABLE=${counters}
Environment=STAGING_DIR=/var/lib/albumstore/staging
Environment=WORKERS=128
Environment=TIMING_LOG=1

[Install]
WantedBy=multi-user.target
EOF

systemctl daemon-reload
systemctl enable --now albumstore

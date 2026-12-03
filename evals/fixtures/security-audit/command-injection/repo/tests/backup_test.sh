#!/bin/sh
mkdir -p /tmp/kojo-backup-fixture && echo data > /tmp/kojo-backup-fixture/file
sh bin/backup.sh /tmp/kojo-backup-fixture >/dev/null && [ -f /tmp/backups/kojo-backup-fixture.tgz ]

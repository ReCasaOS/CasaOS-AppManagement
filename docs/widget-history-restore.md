# Local API-widget history during system restore

The core's history store is under its data directory in `stats/widget-history`. The system backup already excludes the `stats` tree. It carries the existing API-widget definitions and account settings.

AppManagement publishes a device-local restore epoch at
`/var/lib/casaos/stats/widget-history-restore-epoch`. The file contains 32 lowercase hexadecimal characters and a trailing newline and is owned by the service account (root on a box) with mode 0600. It uses the fixed system data path so that restoring a different data-path configuration cannot accidentally reuse an earlier history.

AppManagement initializes the epoch once at startup. Every system restore, clone and rebuild replaces it after stopping the core and before any backed-up data is copied. The replacement and directory entries are synchronized to disk before the copy is allowed to proceed. A failed or interrupted restore retains the replacement. System backups and ordinary updates leave the epoch in place. System backups and restores are serialized so a backup cannot restart services during restoration.

The matching core must validate the current epoch before accessing its history and keep the epoch alongside the local collection policy. If the epoch changes, it must invalidate the old policies, remove the associated history and require explicit opt-in again. A missing or unreadable epoch blocks history. This also covers a restore of exactly the same API-widget file.

Deploy this AppManagement version together with a core that implements the epoch contract. A previously initialized epoch by itself cannot establish which AppManagement binary is currently installed. Before downgrading AppManagement or using an external restoration tool, suspend history and invalidate the epoch through the paired implementation. Restore and recovery through the coordinated versions should be tested before a release. This protocol guards the box's system restore path and does not provide portable history backups.

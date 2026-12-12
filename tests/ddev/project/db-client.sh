#!/usr/bin/bash
set -euo pipefail

# Drush puts credentials in a temporary file and feeds SQL through stdin.
defaults=$(mktemp)
trap 'rm -f "$defaults"' EXIT
printf '[client]\nuser=db\npassword=db\n' > "$defaults"
for client in mysql mariadb; do
    row=$("$client" --defaults-file="$defaults" --database=db --host=db --port=3306 --silent -A \
        <<< 'SELECT value FROM acceptance WHERE id=1')
    if [[ $row != "$DDEV_SITENAME" ]]; then
        echo "$client returned '$row' for $DDEV_SITENAME" >&2
        exit 1
    fi
done

for dump in mysqldump mariadb-dump; do
    "$dump" --defaults-file="$defaults" db -h db -P 3306 --no-create-info acceptance | grep -F "$DDEV_SITENAME"
done

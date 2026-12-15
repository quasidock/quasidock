#!/usr/bin/bash
set -euo pipefail

pg_isready -q
pg_isready -q -h db -p 5432

row=$(psql -XAt -c 'SELECT value FROM acceptance WHERE id=1')
if [[ $row != "$DDEV_SITENAME" ]]; then
    echo "psql (env) returned '$row' for $DDEV_SITENAME" >&2
    exit 1
fi

row_flags=$(psql -h db -p 5432 -U db -d db -XAt -c 'SELECT value FROM acceptance WHERE id=1')
if [[ $row_flags != "$DDEV_SITENAME" ]]; then
    echo "psql (-h db -p 5432) returned '$row_flags' for $DDEV_SITENAME" >&2
    exit 1
fi

row_eq=$(psql --host=db --port=5432 --username=db --dbname=db -XAt -c 'SELECT value FROM acceptance WHERE id=1')
if [[ $row_eq != "$DDEV_SITENAME" ]]; then
    echo "psql (--host=db --port=5432) returned '$row_eq' for $DDEV_SITENAME" >&2
    exit 1
fi

pg_dump -h db -p 5432 -U db -d db --data-only --table=acceptance | grep -F "$DDEV_SITENAME"

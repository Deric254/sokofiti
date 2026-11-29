# PostgreSQL 16 + PostGIS + pgvector + pg_trgm: the one system of record, in dev, CI and production.
#
# Official postgres image, not postgis/postgis: that tag sits on Debian bullseye, whose apt.postgresql.org repo was
# withdrawn (HTTP 404), so `apt-get update` fails there. The official image tracks a supported Debian release and
# already has the matching pgdg source, so both extensions install as ordinary packages.
FROM postgres:16-bookworm

RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      postgresql-16-postgis-3 \
      postgresql-16-pgvector \
 && rm -rf /var/lib/apt/lists/* \
 # fail the build here, with a clear message, if an extension did not land (instead of at migration time)
 && for ext in postgis vector pg_trgm; do \
      test -f "/usr/share/postgresql/16/extension/${ext}.control" \
        || { echo "missing extension: ${ext}" >&2; exit 1; }; \
    done \
 && mkdir -p /wal-archive && chown postgres:postgres /wal-archive

COPY postgresql.conf /etc/postgresql/postgresql.conf
COPY archive-wal.sh /usr/local/bin/archive-wal.sh
COPY init.sql /docker-entrypoint-initdb.d/20-extensions.sql
RUN chmod 0755 /usr/local/bin/archive-wal.sh

CMD ["postgres", "-c", "config_file=/etc/postgresql/postgresql.conf"]

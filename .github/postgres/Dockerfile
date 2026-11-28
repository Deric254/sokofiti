# Test database for CI: PostgreSQL 16 + PostGIS + pgvector + pg_trgm (pg_trgm ships with Postgres contrib).
#
# Why the official postgres image and not postgis/postgis: the postgis/postgis:16-3.5 tag is built on Debian
# bullseye, and apt.postgresql.org withdrew its bullseye-pgdg repository (HTTP 404), so `apt-get update`
# fails there. The official postgres image tracks a supported Debian release (bookworm) and already has the
# matching pgdg apt source configured, so both extensions install as ordinary packages.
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
    done

COPY init.sql /docker-entrypoint-initdb.d/20-extensions.sql

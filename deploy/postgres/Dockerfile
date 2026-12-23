# PostgreSQL 18 + PostGIS with pgBackRest (MIT) for continuous WAL archiving
# to an encrypted R2 bucket (DR-01: recovery point under 5 minutes).
# Build: docker build -t bricksmela-postgres:18-3.7 deploy/postgres
FROM postgis/postgis:18-3.7@sha256:5444531ee802df86c55f9c9b36f95b1c56b99768278c48105e9e927fe8359a7a
RUN apt-get update \
 && apt-get install -y --no-install-recommends pgbackrest ca-certificates \
 && rm -rf /var/lib/apt/lists/* \
 && mkdir -p /var/log/pgbackrest /var/spool/pgbackrest \
 && chown postgres:postgres /var/log/pgbackrest /var/spool/pgbackrest
COPY pgbackrest.conf /etc/pgbackrest/pgbackrest.conf

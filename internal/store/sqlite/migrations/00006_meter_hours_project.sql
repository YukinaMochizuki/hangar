-- +goose Up
-- A folded hour is one row per project the object was in during it, so an
-- hour that spans a move bills each minute to the project it was in
-- (docs/decisions/billing.md).
CREATE TABLE meter_hours_by_project (
    tenant   TEXT    NOT NULL,
    uid      TEXT    NOT NULL,
    item     TEXT    NOT NULL,
    hour     INTEGER NOT NULL,
    project  TEXT    NOT NULL,
    quantity INTEGER NOT NULL,
    kind     TEXT    NOT NULL,
    name     TEXT    NOT NULL,
    PRIMARY KEY (tenant, uid, item, hour, project)
) WITHOUT ROWID;

INSERT INTO meter_hours_by_project (tenant, uid, item, hour, project, quantity, kind, name)
SELECT tenant, uid, item, hour, project, quantity, kind, name
FROM meter_hours;

DROP TABLE meter_hours;
ALTER TABLE meter_hours_by_project RENAME TO meter_hours;
CREATE INDEX meter_hours_tenant_hour ON meter_hours (tenant, hour);

-- +goose Down
CREATE TABLE meter_hours_by_uid (
    tenant   TEXT    NOT NULL,
    uid      TEXT    NOT NULL,
    item     TEXT    NOT NULL,
    hour     INTEGER NOT NULL,
    quantity INTEGER NOT NULL,
    kind     TEXT    NOT NULL,
    project  TEXT    NOT NULL,
    name     TEXT    NOT NULL,
    PRIMARY KEY (tenant, uid, item, hour)
) WITHOUT ROWID;

INSERT INTO meter_hours_by_uid (tenant, uid, item, hour, quantity, kind, project, name)
SELECT tenant, uid, item, hour, SUM(quantity), MAX(kind), MAX(project), MAX(name)
FROM meter_hours
GROUP BY tenant, uid, item, hour;

DROP TABLE meter_hours;
ALTER TABLE meter_hours_by_uid RENAME TO meter_hours;
CREATE INDEX meter_hours_tenant_hour ON meter_hours (tenant, hour);

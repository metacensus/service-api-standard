-- The device links a signed-in member mints to enroll a new device, each as its
-- DeviceLink record. A link lives until expires, read against the service's
-- clock; CreateDeviceLink deletes the expired rows first, so code is unique
-- among the rows left. The state is the record's own, which the claim compares.
CREATE TABLE device_links (
    id      text        PRIMARY KEY,
    code    text        NOT NULL UNIQUE,
    expires timestamptz NOT NULL,
    record  jsonb       NOT NULL
);
CREATE INDEX device_links_expires ON device_links (expires);

-- The device links a signed-in member mints to enroll a new device, each as its
-- DeviceLink record. A link lives until expires, read against the database's
-- clock; CreateDeviceLink deletes the expired rows first, so code is unique
-- among the rows left, and state is what the conditional claim compares.
CREATE TABLE device_links (
    id      text        PRIMARY KEY,
    code    text        NOT NULL UNIQUE,
    state   text        NOT NULL,
    expires timestamptz NOT NULL,
    record  jsonb       NOT NULL
);

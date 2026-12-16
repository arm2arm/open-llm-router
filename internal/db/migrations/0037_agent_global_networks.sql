-- Administrators may set one global IP allowlist for agent administration keys.
-- It is a ceiling: a request must match both this list and the key's own
-- networks. An empty list leaves each key's allowlist as the only restriction.
CREATE TABLE admin_api_policy (
 id boolean PRIMARY KEY DEFAULT true CHECK(id),
 allowed_networks text[] NOT NULL DEFAULT '{}' CHECK(cardinality(allowed_networks)<=64),
 updated timestamptz
);
INSERT INTO admin_api_policy(id) VALUES(true);

-- Before decision 126 every installed module had an inbox. Preserve that
-- right on rollback too, without changing the historical consent hashes.
-- CASE guards JSON functions against malformed data, including NUL suffixes.
UPDATE instances
SET manifest = CAST(json_insert(CAST(manifest AS TEXT), '$.storage.inbox', json('true')) AS BLOB)
WHERE CASE WHEN instr(manifest, x'00') = 0 AND json_valid(CAST(manifest AS TEXT)) THEN
  json_type(CAST(manifest AS TEXT)) = 'object'
  AND coalesce(json_type(CAST(manifest AS TEXT), '$.storage'), 'object') = 'object'
  AND json_type(CAST(manifest AS TEXT), '$.storage.inbox') IS NULL
END;

UPDATE instance_backups
SET manifest = CAST(json_insert(CAST(manifest AS TEXT), '$.storage.inbox', json('true')) AS BLOB)
WHERE CASE WHEN instr(manifest, x'00') = 0 AND json_valid(CAST(manifest AS TEXT)) THEN
  json_type(CAST(manifest AS TEXT)) = 'object'
  AND coalesce(json_type(CAST(manifest AS TEXT), '$.storage'), 'object') = 'object'
  AND json_type(CAST(manifest AS TEXT), '$.storage.inbox') IS NULL
END;

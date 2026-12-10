ALTER TABLE instances ADD COLUMN proxy_key BLOB
  CHECK (proxy_key IS NULL OR (typeof(proxy_key) = 'blob' AND length(proxy_key) = 32));

CREATE TABLE items (id TEXT PRIMARY KEY);
CREATE TABLE tags (item TEXT, note TEXT DEFAULT '', CHECK (note <> 'item, x'));
CREATE TABLE audit (id TEXT);
CREATE TABLE events (id TEXT);
CREATE TABLE archived (id TEXT);
CREATE TABLE rollup (n INTEGER);
CREATE TABLE ledger (id TEXT);
CREATE VIEW item_count AS
  SELECT COUNT(*) AS n FROM rollup;

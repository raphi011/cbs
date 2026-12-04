-- Dev only: the role of the database viewer in compose.yaml (pgweb). It
-- reads every table of every database, past row-level security, and can
-- write nothing.
CREATE ROLE cbs_viewer LOGIN PASSWORD 'cbs_viewer' BYPASSRLS;
GRANT pg_read_all_data TO cbs_viewer;

-- Rows derived from facts the platform's retention has dropped are removed, so
-- an incremental build equals a build from scratch (ADR-123 §3, §6). Every
-- fact that landed before kamarkat_retention_boundary has been dropped.
{% macro drop_rows_below_retention(relation) %}
  {%- set boundary = var('kamarkat_retention_boundary') -%}
  {%- if boundary -%}
    delete from {{ relation }} where ingested_at < '{{ boundary }}'::timestamptz
  {%- else -%}
    select 1
  {%- endif -%}
{% endmacro %}

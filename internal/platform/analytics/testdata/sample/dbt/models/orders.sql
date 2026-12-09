-- A sample model set (ADR-123 acceptance 8): one fact type, carried by scope.
{{ config(
    materialized='incremental',
    unique_key='order_key',
    post_hook="{{ drop_rows_below_retention(this) }}"
) }}
select
    key as order_key,
    scope,
    (payload->>'amount')::numeric as amount,
    occurred_at,
    ingested_at
from {{ source('kamarkat', 'facts_since_last_build' if is_incremental() else 'facts') }}
where type = 'order'

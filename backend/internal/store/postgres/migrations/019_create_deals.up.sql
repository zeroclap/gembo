-- Deals and their event timeline (issue #210, design in #205).
--
-- A deal is a thin row made with its position: the offer that was accepted and
-- the request that accepted it. deal_events is append-only. Venue facts stay in
-- orders, fills, funding_payments and ledger_entries and are not copied.
CREATE TABLE IF NOT EXISTS deals (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id         UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    opportunity_key TEXT NOT NULL,
    strategy        TEXT NOT NULL,          -- 'funding' | 'spread'
    origin          TEXT NOT NULL,          -- 'operator' | 'legacy'
    state           TEXT NOT NULL,
    offer_at_create JSONB NOT NULL,         -- domain.Offer
    offer_shown     JSONB,                  -- domain.Offer, client-supplied; NULL = same version or not sent
    offer_drift     JSONB,                  -- domain.OfferDrift
    request         JSONB NOT NULL,         -- domain.DealRequest: credential ids, never a key
    bounds          JSONB,                  -- domain.DealBounds
    created_by      JSONB NOT NULL,         -- domain.Actor
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    ended_at        TIMESTAMPTZ,
    end_reason      TEXT,                   -- the close reason, or 'cancelled'
    CONSTRAINT deals_state_ck CHECK (state IN ('entering','held','exiting','closed','cancelled','failed'))
);
CREATE INDEX IF NOT EXISTS idx_deals_user_created ON deals (user_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_deals_user_state ON deals (user_id, state) WHERE ended_at IS NULL;

-- A position belongs to a deal, one to one today: allowing more is dropping the
-- unique index.
ALTER TABLE positions ADD COLUMN IF NOT EXISTS deal_id UUID REFERENCES deals(id) ON DELETE RESTRICT;
CREATE UNIQUE INDEX IF NOT EXISTS uq_positions_deal ON positions (deal_id) WHERE deal_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS deal_events (
    id          BIGSERIAL PRIMARY KEY,     -- no per-deal counter to lock
    deal_id     UUID NOT NULL REFERENCES deals(id) ON DELETE CASCADE,
    user_id     UUID NOT NULL,
    position_id UUID REFERENCES positions(id) ON DELETE SET NULL,
    at          TIMESTAMPTZ NOT NULL,
    kind        TEXT NOT NULL,
    actor       JSONB NOT NULL,            -- domain.Actor
    v           SMALLINT NOT NULL DEFAULT 1,
    payload     JSONB NOT NULL DEFAULT '{}',
    derived     BOOLEAN NOT NULL DEFAULT FALSE,
    -- A larger payload is a bug; it must not fill the free tier.
    CONSTRAINT deal_events_payload_size CHECK (pg_column_size(payload) <= 8192)
);
CREATE INDEX IF NOT EXISTS idx_deal_events_deal ON deal_events (deal_id, at, id);
CREATE INDEX IF NOT EXISTS idx_deal_events_user_kind_at ON deal_events (user_id, kind, at);

-- Backfill: every position without a deal gets a legacy one and the events that
-- are known from the row, marked derived. Nothing is guessed: the request and
-- the actors were never stored. A typed snapshot (schema 1) is copied into the
-- offer columns, an untyped one is wrapped as schema 0.
WITH todo AS MATERIALIZED (
    SELECT p.id AS position_id, gen_random_uuid() AS deal_id, p.user_id,
           COALESCE(p.arbitrage_type, 'funding') AS strategy,
           COALESCE(p.arbitrage_type, 'funding') || '|' || p.symbol || '|' ||
               p.long_exchange_id || '|' || p.short_exchange_id AS key,
           p.status, p.snapshot, p.close_reason, p.total_funding_pnl,
           p.created_at, p.closed_at, p.updated_at
    FROM positions p
    WHERE p.deal_id IS NULL
), ins AS (
    INSERT INTO deals (id, user_id, opportunity_key, strategy, origin, state,
                       offer_at_create, offer_shown, offer_drift, request, created_by,
                       created_at, ended_at, end_reason)
    SELECT t.deal_id, t.user_id, t.key, t.strategy, 'legacy',
           CASE t.status
               WHEN 'open' THEN 'held' WHEN 'partially_open' THEN 'held'
               WHEN 'closing' THEN 'exiting' WHEN 'closed' THEN 'closed'
               WHEN 'failed' THEN 'failed' ELSE 'entering'
           END,
           CASE
               WHEN t.snapshot->>'schema' = '1' THEN t.snapshot - 'offer_shown' - 'offer_drift'
               WHEN t.snapshot = '{}'::jsonb THEN
                   jsonb_build_object('schema', 0, 'key', t.key, 'absent', 'legacy_empty')
               WHEN t.snapshot ? 'absent' THEN
                   jsonb_build_object('schema', 0, 'key', t.key, 'absent', t.snapshot->>'absent')
               ELSE jsonb_build_object('schema', 0, 'key', t.key, 'legacy', t.snapshot)
           END,
           CASE WHEN t.snapshot->>'schema' = '1' THEN t.snapshot->'offer_shown' END,
           CASE WHEN t.snapshot->>'schema' = '1' THEN t.snapshot->'offer_drift' END,
           '{}'::jsonb, '{"kind":"unknown"}'::jsonb, t.created_at,
           CASE t.status WHEN 'closed' THEN COALESCE(t.closed_at, t.updated_at)
                         WHEN 'failed' THEN t.updated_at END,
           CASE WHEN t.status = 'closed' THEN t.close_reason END
    FROM todo t
), linked AS (
    UPDATE positions p SET deal_id = t.deal_id FROM todo t WHERE p.id = t.position_id
)
INSERT INTO deal_events (deal_id, user_id, position_id, at, kind, actor, v, payload, derived)
SELECT t.deal_id, t.user_id, t.position_id, t.created_at, 'created', '{"kind":"unknown"}'::jsonb, 1,
       jsonb_build_object('position_id', t.position_id), TRUE
FROM todo t
UNION ALL
SELECT t.deal_id, t.user_id, t.position_id, COALESCE(t.closed_at, t.updated_at), 'closed',
       '{"kind":"unknown"}'::jsonb, 1,
       jsonb_build_object('close_reason', COALESCE(t.close_reason, ''),
                          'total_funding_pnl', COALESCE(t.total_funding_pnl, 0)::text), TRUE
FROM todo t
WHERE t.status = 'closed';

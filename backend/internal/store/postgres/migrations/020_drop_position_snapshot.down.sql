-- The column comes back holding what each position's deal holds, in the form it
-- was written in: the typed offer with what the client showed, the untyped
-- opportunity of before offers were typed, {"absent": "..."} or {}.
ALTER TABLE positions ADD COLUMN IF NOT EXISTS snapshot JSONB NOT NULL DEFAULT '{}';

UPDATE positions p SET snapshot = CASE
    WHEN d.offer_at_create->>'schema' = '1' THEN
        d.offer_at_create
        || CASE WHEN d.offer_shown IS NULL THEN '{}'::jsonb
                ELSE jsonb_build_object('offer_shown', d.offer_shown) END
        || CASE WHEN d.offer_drift IS NULL THEN '{}'::jsonb
                ELSE jsonb_build_object('offer_drift', d.offer_drift) END
    WHEN d.offer_at_create ? 'legacy' THEN d.offer_at_create->'legacy'
    WHEN d.offer_at_create->>'absent' = 'legacy_empty' THEN '{}'::jsonb
    ELSE jsonb_build_object('absent', d.offer_at_create->>'absent')
END
FROM deals d
WHERE d.id = p.deal_id;

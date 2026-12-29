-- WhiteBIT keys can be stored (issue #337): api_key and api_secret are the
-- venue's API key and secret. The list is only widened, so the release before
-- this one keeps working.
ALTER TABLE exchange_credentials DROP CONSTRAINT IF EXISTS exchange_credentials_exchange_id_check;
ALTER TABLE exchange_credentials ADD CONSTRAINT exchange_credentials_exchange_id_check CHECK (
    exchange_id IN ('aster', 'binance', 'bybit', 'gate', 'hyperliquid', 'okx', 'whitebit')
);

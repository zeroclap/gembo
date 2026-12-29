-- Hyperliquid keys can be stored (issue #246): api_key holds the main wallet's
-- address and api_secret the private key of the API wallet that signs for it. The
-- list is only widened, so the release before this one keeps working.
ALTER TABLE exchange_credentials DROP CONSTRAINT IF EXISTS exchange_credentials_exchange_id_check;
ALTER TABLE exchange_credentials ADD CONSTRAINT exchange_credentials_exchange_id_check CHECK (
    exchange_id IN ('aster', 'binance', 'bybit', 'gate', 'hyperliquid', 'okx')
);

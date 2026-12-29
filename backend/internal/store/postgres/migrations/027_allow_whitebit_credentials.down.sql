-- NOT VALID: stored WhiteBIT keys stay, and no new one can be written.
ALTER TABLE exchange_credentials DROP CONSTRAINT IF EXISTS exchange_credentials_exchange_id_check;
ALTER TABLE exchange_credentials ADD CONSTRAINT exchange_credentials_exchange_id_check CHECK (
    exchange_id IN ('aster', 'binance', 'bybit', 'gate', 'hyperliquid', 'okx')
) NOT VALID;

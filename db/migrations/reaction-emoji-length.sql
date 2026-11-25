-- Widen reply_reactions emoji byte limit from 32 to 64 to allow full standard
-- Unicode ZWJ/skin-tone emoji sequences (e.g. 👩🏻‍❤️‍💋‍👨🏿 is 35 UTF-8 bytes).
BEGIN;
DO $$
DECLARE
  c record;
BEGIN
  FOR c IN
    SELECT conname
    FROM pg_constraint
    WHERE conrelid = 'content.reply_reactions'::regclass
      AND contype = 'c'
      AND pg_get_constraintdef(oid) LIKE '%octet_length(emoji)%'
  LOOP
    EXECUTE format('ALTER TABLE content.reply_reactions DROP CONSTRAINT %I', c.conname);
  END LOOP;

  ALTER TABLE content.reply_reactions
    ADD CONSTRAINT reply_reactions_emoji_check
    CHECK (octet_length(emoji) BETWEEN 1 AND 64);
END $$;
COMMIT;

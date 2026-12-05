WITH ranked AS (
    SELECT id,
           row_number() OVER (
               PARTITION BY user_id, session_id, client_message_id
               ORDER BY created_at ASC, id ASC
           ) AS duplicate_rank
    FROM commands
    WHERE client_message_id <> '' AND session_id IS NOT NULL
)
UPDATE commands AS command
SET client_message_id = ''
FROM ranked
WHERE command.id = ranked.id AND ranked.duplicate_rank > 1;

CREATE UNIQUE INDEX IF NOT EXISTS commands_client_message_idx
ON commands(user_id, session_id, client_message_id)
WHERE client_message_id <> '' AND session_id IS NOT NULL;

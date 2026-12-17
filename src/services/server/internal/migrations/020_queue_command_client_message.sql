-- Queue-dispatched commands are Server-generated: their logical message id is
-- the queue row's client item id (so the durable user/message correlates with
-- the row and its optimistic echo), while retries and lease recovery may
-- legitimately create several command rows carrying that same id. Those
-- commands are idempotent through their command id
-- (queue:<item>:<attempt>:<revision>), never through the client message id, so
-- the client-send dedupe index must not cover them.
DROP INDEX IF EXISTS commands_client_message_idx;

CREATE UNIQUE INDEX IF NOT EXISTS commands_client_message_idx
ON commands(user_id, session_id, client_message_id)
WHERE client_message_id <> ''
  AND session_id IS NOT NULL
  AND id NOT LIKE 'queue:%'
  AND id NOT LIKE 'queue-steer:%';

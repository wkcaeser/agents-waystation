-- 026: explicit repair request for a retained session window.
--
-- Identity/split-message replay conflicts can leave the retained window
-- internally valid but stale or truncated. Marking the coverage row lets the
-- existing repair path reset the window and re-materialize it from the native
-- session without adding another structural heuristic.
ALTER TABLE session_event_coverage
    ADD COLUMN IF NOT EXISTS needs_repair boolean NOT NULL DEFAULT false;

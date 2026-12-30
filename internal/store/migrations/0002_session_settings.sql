-- Settings of a running session, and copies of sessions (F-14, F-39).
ALTER TABLE sessions ADD COLUMN effort TEXT;        -- low, medium, high, xhigh, max; NULL = the agent's own default
ALTER TABLE sessions ADD COLUMN forked_from TEXT;   -- the session this one was copied from
ALTER TABLE sessions ADD COLUMN next_settings TEXT; -- JSON: settings that wait for the end of the turn

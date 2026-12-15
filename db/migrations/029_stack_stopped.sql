-- 029_stack_stopped.sql
--
-- APL-677: a stack stopped on purpose (stop-all) came back when its repo's CI
-- called the deploy token: the recreate started the stopped container. A
-- container's status cannot tell a deliberate stop from a crash (the runner
-- maps every exited container to "stopped"), so the operator's intent is
-- recorded on the stack. stop-all sets it, start-all clears it, and deploy
-- tokens refuse with 409 while it is set.
--
-- Additive with a default; read and written only by query/stack_stopped.query.go
-- (not stackColumns), so a failed migration degrades only this guard.

ALTER TABLE stacks
    ADD COLUMN IF NOT EXISTS stopped TINYINT(1) NOT NULL DEFAULT 0 AFTER active;

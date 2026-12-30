-- 007: the detection description gets its own column instead of resolution_notes.
ALTER TABLE exceptions ADD COLUMN IF NOT EXISTS description TEXT;

UPDATE exceptions
SET description = resolution_notes, resolution_notes = NULL
WHERE status IN ('OPEN', 'UNDER_REVIEW') AND resolved_by IS NULL AND description IS NULL;

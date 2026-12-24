-- Issue keys are looked up without case, which the UNIQUE index on key cannot serve.
CREATE INDEX idx_issues_key_nocase ON issues (key COLLATE NOCASE);
CREATE INDEX idx_issue_relations_related ON issue_relations (related_id);
CREATE INDEX idx_issues_parent ON issues (parent_id);

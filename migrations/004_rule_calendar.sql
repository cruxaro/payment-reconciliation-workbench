ALTER TABLE rule ADD COLUMN business_days boolean NOT NULL DEFAULT false;
ALTER TABLE rule ADD COLUMN holidays text[] NOT NULL DEFAULT '{}';
ALTER TABLE rule ADD CONSTRAINT rule_calendar_valid CHECK (
  cardinality(holidays) <= 128 AND (business_days OR cardinality(holidays) = 0)
);

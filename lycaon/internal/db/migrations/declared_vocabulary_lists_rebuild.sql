CREATE TABLE %[1]s %[3]s;
INSERT INTO %[1]s (%[4]s, carries_guidance) SELECT %[4]s, %[5]s FROM %[2]s;
DROP TABLE %[2]s;
ALTER TABLE %[1]s RENAME TO %[2]s;

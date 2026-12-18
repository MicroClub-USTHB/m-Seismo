-- migrate:up
-- The symbols file of an obfuscated Flutter build (--split-debug-info).
ALTER TABLE app_symbol_files DROP CONSTRAINT app_symbol_files_kind_check;
ALTER TABLE app_symbol_files ADD CONSTRAINT app_symbol_files_kind_check CHECK (kind IN ('proguard', 'dsym', 'dart'));

-- migrate:down
DELETE FROM app_symbol_files WHERE kind = 'dart';
ALTER TABLE app_symbol_files DROP CONSTRAINT app_symbol_files_kind_check;
ALTER TABLE app_symbol_files ADD CONSTRAINT app_symbol_files_kind_check CHECK (kind IN ('proguard', 'dsym'));

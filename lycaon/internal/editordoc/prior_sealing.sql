SELECT EXISTS(SELECT 1 FROM store_meta WHERE key='recovery-storage/editor-v1' AND value IN (
  -- codegen:RecoveryStorageState:start
  'compact', 'complete'
  -- codegen:RecoveryStorageState:end
))

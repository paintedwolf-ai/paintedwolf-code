package readcaps

// LineLimit caps read pagination for workers and coordinators. It bounds the
// lines returned, not the bytes ingested — MaxFileBytes sets that.
const LineLimit = 2000

// MaxFileBytes matches the per-file search limit so searchable files remain readable.
const MaxFileBytes = 8 << 20

// MaxMutationBytes bounds native text tool mutations, matching blob retention.
const MaxMutationBytes = 4 << 20

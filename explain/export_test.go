package explain

// Exported wrappers for internal symbols used in package-external tests.

var (
	BuildAnyArgs         = buildAnyArgs
	CheckReadOnly        = checkReadOnly
	ParseTimestampParams = parseTimestampParams
	ParsePGTimestamp     = parsePGTimestamp
)

const PgEpochUnix = pgEpochUnix

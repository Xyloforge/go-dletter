package dletter

// Option configures a [Logger] created by [New].
type Option func(*config)

// config holds the settings an [Option] can change.
type config struct {
	maxSizeMB  int
	maxBackups int
	maxAgeDays int
	compress   bool
	syncWrites bool
}

const defaultMaxSizeMB = 100

func defaultConfig() config {
	return config{
		maxSizeMB:  defaultMaxSizeMB,
		maxBackups: 5,
		maxAgeDays: 14,
		compress:   false, // compression races with Replay; see README "Durability and limits"
	}
}

// WithMaxSize sets the maximum size in megabytes of the log file before it gets rotated.
func WithMaxSize(megabytes int) Option {
	return func(c *config) {
		c.maxSizeMB = megabytes
	}
}

// WithMaxBackups sets the maximum number of old log files to retain.
// Rotated files beyond this count are deleted even if they have not been replayed yet.
func WithMaxBackups(count int) Option {
	return func(c *config) {
		c.maxBackups = count
	}
}

// WithMaxAge sets the maximum number of days to retain old log files based on the timestamp encoded in their filename.
// Rotated files older than this are deleted even if they have not been replayed yet.
func WithMaxAge(days int) Option {
	return func(c *config) {
		c.maxAgeDays = days
	}
}

// WithCompress determines if the rotated log files should be compressed using gzip.
func WithCompress(compress bool) Option {
	return func(c *config) {
		c.compress = compress
	}
}

// WithSyncWrites makes [Log], [LogPermanent] and the replay checkpoint call
// fsync before returning, so a write that returned nil is on stable storage,
// not only in the operating system's page cache. It costs one extra
// open/fsync/close per call. It is off by default.
//
// Only file contents are synced: the directory entry of a file created by
// rotation is not. If the fsync itself fails, the call returns an error even
// though the line may already be in the file.
func WithSyncWrites(enabled bool) Option {
	return func(c *config) {
		c.syncWrites = enabled
	}
}

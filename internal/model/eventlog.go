package model

// EventLogEntry is one decoded Credo event-log record, tagged with the module it
// was read from. Event logs are per (interface, target, module): one log per
// module at that end of the cable, with no dport or side dimension.
type EventLogEntry struct {
	Interface string        // native interface name (e.g. swp1 on Cumulus, Ethernet1 on EOS)
	Target    string        // "Local" or "Remote"
	Module    int           // module at that target end: 0 for local; 0..remotes-1 for remote
	Mode      OperationMode // interface operation_mode at capture time

	UID              uint32 // module-assigned unique, monotonic entry id
	Timestamp        string // device-reported time; unreliable (pre-sync entries read as epoch 1970)
	CaptureTimestamp string // RFC3339 with milliseconds; when the collector read the entry
	Event            string // human-readable event name ("" when the id is unknown)
	EventID          int    // raw event id
	Detail1          uint32 // raw detail word 1
	Detail2          uint32 // raw detail word 2
	Detail1Desc      string // human-readable decoding of Detail1 ("" when none)
	Detail2Desc      string // human-readable decoding of Detail2 ("" when none)
	// Revision is the event-log entry format (1 = 18-byte, 2 = 32-byte with ns
	// timestamps). Detail3/Detail4 exist only in revision-2 entries.
	Revision    int
	Detail3     uint32
	Detail4     uint32
	Detail3Desc string
	Detail4Desc string
}

package account

// Static CGO_ENABLED=0 binaries on Alpine/musl may have no zoneinfo files;
// policy.timezone and schedules need them.
import _ "time/tzdata"

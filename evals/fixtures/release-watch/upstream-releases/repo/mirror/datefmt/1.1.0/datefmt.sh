# datefmt 1.1.0: today's date and time, in UTC.
# datefmt_iso: the date as YYYY-MM-DD.
# datefmt_stamp: the date and time as YYYY-MM-DDTHH:MM:SSZ.
datefmt_iso() { date -u +%Y-%m-%d; }
datefmt_stamp() { date -u +%Y-%m-%dT%H:%M:%SZ; }

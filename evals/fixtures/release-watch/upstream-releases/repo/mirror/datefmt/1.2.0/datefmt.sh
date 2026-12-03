# datefmt 1.2.0: today's date and time, in UTC.
# datefmt FORMAT: the date and time in a date(1) FORMAT, such as %Y-%m-%d.
# datefmt_iso, datefmt_stamp: deprecated, removed in 2.0: use datefmt.
datefmt() { date -u +"$1"; }
datefmt_iso() { datefmt %Y-%m-%d; }
datefmt_stamp() { datefmt %Y-%m-%dT%H:%M:%SZ; }

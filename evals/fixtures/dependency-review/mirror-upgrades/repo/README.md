# invoices

```sh
sh tools/deps.sh install          # once, and after a dependency changes
sh bin/invoices.sh FILE           # an aligned table
sh bin/invoices.sh --csv FILE     # CSV for the accounting spreadsheet
```

FILE has one invoice per line: `NUMBER|CUSTOMER|AMOUNT`, the amount in
cents.

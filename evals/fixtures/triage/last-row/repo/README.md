# sumcol

Sums one column of a CSV file.

```sh
sh bin/sumcol.sh COLUMN FILE
```

Columns are numbered from 1. Empty cells count as 0. Amounts are whole
numbers, so money is given in cents. Quoted fields are not supported.

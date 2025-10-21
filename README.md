# MySQL Compare

Compare MySQL database schemas between two servers and identify differences.

## What it does

- Compares tables, columns, indexes, foreign keys, views, triggers, and stored procedures
- Shows structural differences between databases
- Helps maintain schema consistency across environments
- Safe read-only operations

## Building

```bash
git clone https://github.com/mrfade/mysql-compare.git
cd mysql-compare
go build -o mysql-compare main.go
```

## Usage

```bash
./mysql-compare \
  --a-host=server1 --a-user=user1 --a-pass=pass1 --a-db=db1 \
  --b-host=server2 --b-user=user2 --b-pass=pass2 --b-db=db2
```

### Options

- `--a-*`: Server A connection parameters (host, port, user, pass, db)
- `--b-*`: Server B connection parameters (host, port, user, pass, db)  
- `--ignore-definer`: Ignore DEFINER differences (recommended)
- `--ignore-auto-inc`: Ignore AUTO_INCREMENT values
- `--show-json`: Output raw JSON models

### Example

```bash
./mysql-compare \
  --a-host=prod-db --a-user=readonly --a-pass=secret --a-db=myapp \
  --b-host=staging-db --b-user=readonly --b-pass=secret --b-db=myapp \
  --ignore-definer --ignore-auto-inc
```

## Output

Reports show differences in:
- Schema options (charset, collation)
- Tables (presence, structure, options)
- Columns (types, constraints, order)
- Indexes and foreign keys
- Views, triggers, and stored procedures

Only requires SELECT permissions on INFORMATION_SCHEMA.
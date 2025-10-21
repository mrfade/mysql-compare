package main

import (
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"regexp"
	"sort"
	"strings"
	"time"

	_ "github.com/go-sql-driver/mysql"
)

type SchemaModel struct {
	Database   string                   `json:"database"`
	SchemaOpts map[string]string        `json:"schema_opts"`
	Tables     map[string]*TableModel   `json:"tables"`
	Views      map[string]*ViewModel    `json:"views"`
	Triggers   map[string]*TriggerModel `json:"triggers"`
	Routines   map[string]*RoutineModel `json:"routines"`
}

type TableModel struct {
	Engine         sql.NullString              `json:"engine"`
	RowFormat      sql.NullString              `json:"row_format"`
	TableCollation sql.NullString              `json:"table_collation"`
	AutoIncrement  *uint64                     `json:"auto_increment,omitempty"`
	Columns        map[string]*ColumnModel     `json:"columns"`
	Indexes        map[string]*IndexModel      `json:"indexes"`
	ForeignKeys    map[string]*ForeignKeyModel `json:"foreign_keys"`
}

type ColumnModel struct {
	Position          int            `json:"position"`
	ColumnType        string         `json:"column_type"`
	DataType          string         `json:"data_type"`
	CharLen           *int64         `json:"char_len,omitempty"`
	NumPrecision      *int64         `json:"num_precision,omitempty"`
	NumScale          *int64         `json:"num_scale,omitempty"`
	DatetimePrecision *int64         `json:"datetime_precision,omitempty"`
	IsNullable        string         `json:"is_nullable"` // YES/NO
	Default           *string        `json:"default,omitempty"`
	Extra             string         `json:"extra"`
	ColumnKey         string         `json:"column_key"` // PRI/UNI/MUL/""
	Collation         sql.NullString `json:"collation"`
}

type IndexModel struct {
	NonUnique int      `json:"non_unique"`
	IndexType string   `json:"index_type"`
	Columns   []string `json:"columns"`
}

type ForeignKeyModel struct {
	Columns    []string `json:"columns"`
	RefTable   string   `json:"ref_table"`
	RefColumns []string `json:"ref_columns"`
	OnUpdate   string   `json:"on_update"`
	OnDelete   string   `json:"on_delete"`
}

type ViewModel struct {
	DefinitionMD5 string `json:"definition_md5"`
	CheckOption   string `json:"check_option"`
	IsUpdatable   string `json:"is_updatable"`
}

type TriggerModel struct {
	Event   string `json:"event"`
	Table   string `json:"table"`
	Timing  string `json:"timing"`
	BodyMD5 string `json:"body_md5"`
}

type RoutineModel struct {
	Returns       sql.NullString `json:"returns"`
	Signature     string         `json:"signature"`
	BodyMD5       string         `json:"body_md5"`
	SecurityType  string         `json:"security_type"`
	SQLDataAccess string         `json:"sql_data_access"`
}

type ConnParams struct {
	Host string
	Port int
	User string
	Pass string
	DB   string
}

func (c ConnParams) DSN() string {
	// Disable time parsing + use multiStatements off; read-only is up to user grants
	return fmt.Sprintf("%s:%s@tcp(%s:%d)/%s?charset=utf8mb4,utf8&parseTime=false&multiStatements=false&timeout=10s&readTimeout=20s&writeTimeout=20s",
		c.User, c.Pass, c.Host, c.Port, c.DB)
}

func md5hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

func normalizeNullable(v string) string {
	up := strings.ToUpper(strings.TrimSpace(v))
	switch up {
	case "YES", "Y", "1", "TRUE":
		return "YES"
	default:
		return "NO"
	}
}

var definerRe = regexp.MustCompile(`(?i)DEFINER\s*=\s*[` + "`" + `'\w@.%:-]+\s`)

func stripDefiner(s string) string {
	return definerRe.ReplaceAllString(s, "")
}

func getSchemaModel(ctx context.Context, db *sql.DB, dbName string, ignoreDefiner, ignoreAutoInc bool) (*SchemaModel, error) {
	// ensure schema exists; set stats expiry 0 for fresh info_schema reads
	if _, err := db.ExecContext(ctx, "SET SESSION information_schema_stats_expiry=0"); err != nil {
		return nil, err
	}
	if _, err := db.ExecContext(ctx, "USE `"+dbName+"`"); err != nil {
		return nil, err
	}

	m := &SchemaModel{
		Database:   dbName,
		SchemaOpts: map[string]string{},
		Tables:     map[string]*TableModel{},
		Views:      map[string]*ViewModel{},
		Triggers:   map[string]*TriggerModel{},
		Routines:   map[string]*RoutineModel{},
	}

	// Schema options
	{
		row := db.QueryRowContext(ctx, `
			SELECT DEFAULT_CHARACTER_SET_NAME, DEFAULT_COLLATION_NAME
			FROM INFORMATION_SCHEMA.SCHEMATA
			WHERE SCHEMA_NAME = ?`, dbName)
		var charset, coll sql.NullString
		if err := row.Scan(&charset, &coll); err == nil {
			if charset.Valid {
				m.SchemaOpts["charset"] = charset.String
			}
			if coll.Valid {
				m.SchemaOpts["collation"] = coll.String
			}
		}
	}

	// Tables overview
	{
		rows, err := db.QueryContext(ctx, `
			SELECT TABLE_NAME, ENGINE, ROW_FORMAT, TABLE_COLLATION, AUTO_INCREMENT
			FROM INFORMATION_SCHEMA.TABLES
			WHERE TABLE_SCHEMA = ? AND TABLE_TYPE = 'BASE TABLE'
			ORDER BY TABLE_NAME`, dbName)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var tname string
			var engine, rowFmt, coll sql.NullString
			var autoInc sql.NullInt64
			if err := rows.Scan(&tname, &engine, &rowFmt, &coll, &autoInc); err != nil {
				return nil, err
			}
			tm := &TableModel{
				Engine:         engine,
				RowFormat:      rowFmt,
				TableCollation: coll,
				Columns:        map[string]*ColumnModel{},
				Indexes:        map[string]*IndexModel{},
				ForeignKeys:    map[string]*ForeignKeyModel{},
			}
			if !ignoreAutoInc && autoInc.Valid {
				ai := uint64(autoInc.Int64)
				tm.AutoIncrement = &ai
			}
			m.Tables[tname] = tm
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	// Columns
	{
		rows, err := db.QueryContext(ctx, `
		SELECT TABLE_NAME, COLUMN_NAME, ORDINAL_POSITION, COLUMN_TYPE, DATA_TYPE,
		       CHARACTER_MAXIMUM_LENGTH, NUMERIC_PRECISION, NUMERIC_SCALE,
		       DATETIME_PRECISION, IS_NULLABLE, COLUMN_DEFAULT, EXTRA,
		       COLUMN_KEY, COLLATION_NAME
		FROM INFORMATION_SCHEMA.COLUMNS
		WHERE TABLE_SCHEMA = ?
		ORDER BY TABLE_NAME, ORDINAL_POSITION`, dbName)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var tname, cname, colType, dataType, isNullable, extra, colKey string
			var pos int
			var charLen, numPrec, numScale, dtPrec sql.NullInt64
			var def sql.NullString
			var coll sql.NullString
			if err := rows.Scan(&tname, &cname, &pos, &colType, &dataType,
				&charLen, &numPrec, &numScale, &dtPrec, &isNullable, &def, &extra, &colKey, &coll); err != nil {
				return nil, err
			}
			tm, ok := m.Tables[tname]
			if !ok {
				continue
			}
			var defPtr *string
			if def.Valid {
				s := def.String
				defPtr = &s
			}
			var chPtr, npPtr, nsPtr, dtPtr *int64
			if charLen.Valid {
				v := charLen.Int64
				chPtr = &v
			}
			if numPrec.Valid {
				v := numPrec.Int64
				npPtr = &v
			}
			if numScale.Valid {
				v := numScale.Int64
				nsPtr = &v
			}
			if dtPrec.Valid {
				v := dtPrec.Int64
				dtPtr = &v
			}
			tm.Columns[cname] = &ColumnModel{
				Position:          pos,
				ColumnType:        colType,
				DataType:          dataType,
				CharLen:           chPtr,
				NumPrecision:      npPtr,
				NumScale:          nsPtr,
				DatetimePrecision: dtPtr,
				IsNullable:        normalizeNullable(isNullable),
				Default:           defPtr,
				Extra:             extra,
				ColumnKey:         colKey,
				Collation:         coll,
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	// Indexes
	{
		rows, err := db.QueryContext(ctx, `
		SELECT TABLE_NAME, INDEX_NAME, NON_UNIQUE, SEQ_IN_INDEX, COLUMN_NAME, INDEX_TYPE
		FROM INFORMATION_SCHEMA.STATISTICS
		WHERE TABLE_SCHEMA = ?
		ORDER BY TABLE_NAME, INDEX_NAME, SEQ_IN_INDEX`, dbName)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var tname, iname, col, idxType string
			var nonUnique, seq int
			if err := rows.Scan(&tname, &iname, &nonUnique, &seq, &col, &idxType); err != nil {
				return nil, err
			}
			tm, ok := m.Tables[tname]
			if !ok {
				continue
			}
			im, ok := tm.Indexes[iname]
			if !ok {
				im = &IndexModel{NonUnique: nonUnique, IndexType: idxType}
				tm.Indexes[iname] = im
			}
			im.Columns = append(im.Columns, fmt.Sprintf("%06d:%s", seq, col))
		}
		// sort & strip seq
		for _, tm := range m.Tables {
			for _, im := range tm.Indexes {
				sort.Strings(im.Columns)
				for i, v := range im.Columns {
					parts := strings.SplitN(v, ":", 2)
					if len(parts) == 2 {
						im.Columns[i] = parts[1]
					}
				}
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	// Foreign keys
	{
		// ref rules
		refRows, err := db.QueryContext(ctx, `
		SELECT CONSTRAINT_NAME, UPDATE_RULE, DELETE_RULE, REFERENCED_TABLE_NAME
		FROM INFORMATION_SCHEMA.REFERENTIAL_CONSTRAINTS
		WHERE CONSTRAINT_SCHEMA = ?`, dbName)
		if err != nil {
			return nil, err
		}
		defer refRows.Close()
		refMap := map[string]map[string]string{}
		for refRows.Next() {
			var cname, uRule, dRule, refTable string
			if err := refRows.Scan(&cname, &uRule, &dRule, &refTable); err != nil {
				return nil, err
			}
			refMap[cname] = map[string]string{
				"on_update": uRule, "on_delete": dRule, "ref_table": refTable,
			}
		}
		if err := refRows.Err(); err != nil {
			return nil, err
		}

		rows, err := db.QueryContext(ctx, `
		SELECT tc.TABLE_NAME, kcu.CONSTRAINT_NAME, kcu.COLUMN_NAME,
		       kcu.REFERENCED_TABLE_NAME, kcu.REFERENCED_COLUMN_NAME, kcu.ORDINAL_POSITION
		FROM INFORMATION_SCHEMA.TABLE_CONSTRAINTS tc
		JOIN INFORMATION_SCHEMA.KEY_COLUMN_USAGE kcu
		  ON tc.CONSTRAINT_SCHEMA=kcu.CONSTRAINT_SCHEMA
		 AND tc.TABLE_NAME=kcu.TABLE_NAME
		 AND tc.CONSTRAINT_NAME=kcu.CONSTRAINT_NAME
		WHERE tc.CONSTRAINT_SCHEMA = ? AND tc.CONSTRAINT_TYPE = 'FOREIGN KEY'
		ORDER BY tc.TABLE_NAME, kcu.CONSTRAINT_NAME, kcu.ORDINAL_POSITION`, dbName)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		type tmpFK struct {
			cols, refCols []string
			refTable      string
			onUpdate      string
			onDelete      string
		}
		tmp := map[string]map[string]*tmpFK{} // table -> cname -> tmpFK
		for rows.Next() {
			var tname, cname, col, refTable, refCol string
			var ord int
			if err := rows.Scan(&tname, &cname, &col, &refTable, &refCol, &ord); err != nil {
				return nil, err
			}
			if _, ok := tmp[tname]; !ok {
				tmp[tname] = map[string]*tmpFK{}
			}
			x, ok := tmp[tname][cname]
			if !ok {
				meta := refMap[cname]
				x = &tmpFK{
					refTable: meta["ref_table"],
					onUpdate: meta["on_update"],
					onDelete: meta["on_delete"],
				}
				tmp[tname][cname] = x
			}
			x.cols = append(x.cols, fmt.Sprintf("%06d:%s", ord, col))
			x.refCols = append(x.refCols, fmt.Sprintf("%06d:%s", ord, refCol))
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		for tname, byC := range tmp {
			tm := m.Tables[tname]
			if tm == nil {
				continue
			}
			for cname, x := range byC {
				sort.Strings(x.cols)
				sort.Strings(x.refCols)
				for i, v := range x.cols {
					x.cols[i] = strings.SplitN(v, ":", 2)[1]
				}
				for i, v := range x.refCols {
					x.refCols[i] = strings.SplitN(v, ":", 2)[1]
				}
				tm.ForeignKeys[cname] = &ForeignKeyModel{
					Columns:    x.cols,
					RefTable:   x.refTable,
					RefColumns: x.refCols,
					OnUpdate:   x.onUpdate,
					OnDelete:   x.onDelete,
				}
			}
		}
	}

	// Views
	{
		rows, err := db.QueryContext(ctx, `
		SELECT TABLE_NAME, VIEW_DEFINITION, CHECK_OPTION, IS_UPDATABLE, DEFINER
		FROM INFORMATION_SCHEMA.VIEWS
		WHERE TABLE_SCHEMA = ?`, dbName)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var vname, defn, checkOpt, updatable, definer sql.NullString
			if err := rows.Scan(&vname, &defn, &checkOpt, &updatable, &definer); err != nil {
				return nil, err
			}
			def := ""
			if defn.Valid {
				def = defn.String
			}
			if ignoreDefiner {
				def = stripDefiner(def)
			}
			m.Views[vname.String] = &ViewModel{
				DefinitionMD5: md5hex(strings.TrimSpace(def)),
				CheckOption:   checkOpt.String,
				IsUpdatable:   updatable.String,
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	// Triggers
	{
		rows, err := db.QueryContext(ctx, `
		SELECT TRIGGER_NAME, EVENT_MANIPULATION, EVENT_OBJECT_TABLE,
		       ACTION_TIMING, ACTION_STATEMENT, DEFINER
		FROM INFORMATION_SCHEMA.TRIGGERS
		WHERE TRIGGER_SCHEMA = ?`, dbName)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var name, event, tbl, timing, stmt, definer sql.NullString
			if err := rows.Scan(&name, &event, &tbl, &timing, &stmt, &definer); err != nil {
				return nil, err
			}
			body := ""
			if stmt.Valid {
				body = stmt.String
			}
			if ignoreDefiner {
				body = stripDefiner(body)
			}
			m.Triggers[name.String] = &TriggerModel{
				Event:   event.String,
				Table:   tbl.String,
				Timing:  timing.String,
				BodyMD5: md5hex(strings.TrimSpace(body)),
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	// Routines & parameters
	paramMap := map[string][]struct {
		Pos  int
		Decl string
	}{}
	{
		rows, err := db.QueryContext(ctx, `
		SELECT SPECIFIC_NAME, ROUTINE_TYPE, ORDINAL_POSITION, PARAMETER_MODE, PARAMETER_NAME, DTD_IDENTIFIER
		FROM INFORMATION_SCHEMA.PARAMETERS
		WHERE SPECIFIC_SCHEMA = ?
		ORDER BY SPECIFIC_NAME, ORDINAL_POSITION`, dbName)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var specName, rtype string
				var pos int
				var mode, pname, dtd sql.NullString
				if err := rows.Scan(&specName, &rtype, &pos, &mode, &pname, &dtd); err != nil {
					return nil, err
				}
				key := rtype + ":" + specName
				decl := strings.TrimSpace(strings.Join([]string{
					mode.String, pname.String, dtd.String,
				}, " "))
				paramMap[key] = append(paramMap[key], struct {
					Pos  int
					Decl string
				}{Pos: pos, Decl: decl})
			}
			if err := rows.Err(); err != nil {
				return nil, err
			}
		}
	}
	{
		rows, err := db.QueryContext(ctx, `
		SELECT ROUTINE_NAME, ROUTINE_TYPE, DTD_IDENTIFIER,
		       ROUTINE_DEFINITION, PARAMETER_STYLE, SQL_DATA_ACCESS, SECURITY_TYPE, DEFINER
		FROM INFORMATION_SCHEMA.ROUTINES
		WHERE ROUTINE_SCHEMA = ?`, dbName)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var name, rtype string
			var returns, body, paramStyle, dataAccess, secType, definer sql.NullString
			if err := rows.Scan(&name, &rtype, &returns, &body, &paramStyle, &dataAccess, &secType, &definer); err != nil {
				return nil, err
			}
			k := rtype + ":" + name
			params := paramMap[k]
			sort.Slice(params, func(i, j int) bool { return params[i].Pos < params[j].Pos })
			var sigParts []string
			for _, p := range params {
				if strings.TrimSpace(p.Decl) != "" {
					sigParts = append(sigParts, p.Decl)
				}
			}
			b := ""
			if body.Valid {
				b = body.String
			}
			if ignoreDefiner {
				b = stripDefiner(b)
			}
			m.Routines[k] = &RoutineModel{
				Returns:       returns,
				Signature:     strings.Join(sigParts, " | "),
				BodyMD5:       md5hex(strings.TrimSpace(b)),
				SecurityType:  secType.String,
				SQLDataAccess: dataAccess.String,
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	return m, nil
}

func diffTopLevelMap(a, b map[string]string) []string {
	var lines []string
	ak, bk := keysStr(a), keysStr(b)
	for _, k := range diffOnlyIn(ak, bk) {
		lines = append(lines, fmt.Sprintf("- only in A: %s", k))
	}
	for _, k := range diffOnlyIn(bk, ak) {
		lines = append(lines, fmt.Sprintf("+ only in B: %s", k))
	}
	for _, k := range intersect(ak, bk) {
		if a[k] != b[k] {
			lines = append(lines, fmt.Sprintf("~ different: %s -> A=%q B=%q", k, a[k], b[k]))
		}
	}
	return lines
}

func keysStr(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func keysAny[T any](m map[string]T) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func diffOnlyIn(a, b []string) []string {
	as := map[string]struct{}{}
	for _, x := range a {
		as[x] = struct{}{}
	}
	var out []string
	for _, x := range a {
		if _, ok := as[x]; ok && !contains(b, x) {
			out = append(out, x)
		}
	}
	return unique(out)
}

func intersect(a, b []string) []string {
	var out []string
	for _, x := range a {
		if contains(b, x) {
			out = append(out, x)
		}
	}
	return out
}

func contains(a []string, s string) bool {
	for _, x := range a {
		if x == s {
			return true
		}
	}
	return false
}

func unique(a []string) []string {
	m := map[string]struct{}{}
	var out []string
	for _, x := range a {
		if _, ok := m[x]; !ok {
			m[x] = struct{}{}
			out = append(out, x)
		}
	}
	sort.Strings(out)
	return out
}

func compare(a, b *SchemaModel) string {
	var out []string

	// Schema options
	out = append(out, "# SCHEMA OPTIONS")
	if lines := diffTopLevelMap(a.SchemaOpts, b.SchemaOpts); len(lines) > 0 {
		for _, l := range lines {
			out = append(out, "  "+l)
		}
	} else {
		out = append(out, "  (no differences)")
	}

	// Tables presence
	out = append(out, "\n# TABLES (presence)")
	ta := keysAny(a.Tables)
	tb := keysAny(b.Tables)
	var pres []string
	for _, k := range diffOnlyIn(ta, tb) {
		pres = append(pres, "  - only in A: "+k)
	}
	for _, k := range diffOnlyIn(tb, ta) {
		pres = append(pres, "  + only in B: "+k)
	}
	if len(pres) == 0 {
		out = append(out, "  (no differences)")
	} else {
		out = append(out, pres...)
	}

	// Table-by-table deep diff
	for _, tname := range intersect(ta, tb) {
		taModel := a.Tables[tname]
		tbModel := b.Tables[tname]
		out = append(out, fmt.Sprintf("\n## TABLE `%s`", tname))

		// Options
		out = append(out, "  - options")
		optsA := map[string]string{
			"engine":          taModel.Engine.String,
			"row_format":      taModel.RowFormat.String,
			"table_collation": taModel.TableCollation.String,
		}
		optsB := map[string]string{
			"engine":          tbModel.Engine.String,
			"row_format":      tbModel.RowFormat.String,
			"table_collation": tbModel.TableCollation.String,
		}
		if taModel.AutoIncrement != nil {
			optsA["auto_increment"] = fmt.Sprintf("%d", *taModel.AutoIncrement)
		}
		if tbModel.AutoIncrement != nil {
			optsB["auto_increment"] = fmt.Sprintf("%d", *tbModel.AutoIncrement)
		}
		if lines := diffTopLevelMap(optsA, optsB); len(lines) > 0 {
			for _, l := range lines {
				out = append(out, "    "+l)
			}
		} else {
			out = append(out, "    (no differences)")
		}

		// Columns presence & order
		out = append(out, "  - columns (presence & order)")
		cak := keysAny(taModel.Columns)
		cbk := keysAny(tbModel.Columns)
		var cl []string
		for _, k := range diffOnlyIn(cak, cbk) {
			cl = append(cl, "    - only in A: "+k)
		}
		for _, k := range diffOnlyIn(cbk, cak) {
			cl = append(cl, "    + only in B: "+k)
		}
		if len(cl) == 0 {
			out = append(out, "    (presence ok)")
		} else {
			out = append(out, cl...)
		}
		// order
		order := func(m map[string]*ColumnModel) []string {
			type kv struct {
				k string
				p int
			}
			var arr []kv
			for k, v := range m {
				arr = append(arr, kv{k, v.Position})
			}
			sort.Slice(arr, func(i, j int) bool { return arr[i].p < arr[j].p })
			out := make([]string, len(arr))
			for i, x := range arr {
				out[i] = x.k
			}
			return out
		}
		oa := order(taModel.Columns)
		ob := order(tbModel.Columns)
		if strings.Join(oa, ",") != strings.Join(ob, ",") {
			out = append(out, fmt.Sprintf("    ~ different order: A=%v B=%v", oa, ob))
		}

		// Column attributes
		for _, col := range intersect(cak, cbk) {
			va := taModel.Columns[col]
			vb := tbModel.Columns[col]
			type diff struct{ K, A, B string }
			var diffs []diff
			grab := func(x *ColumnModel) map[string]string {
				m := map[string]string{
					"position":    fmt.Sprintf("%d", x.Position),
					"column_type": x.ColumnType,
					"data_type":   x.DataType,
					"is_nullable": x.IsNullable,
					"extra":       x.Extra,
					"column_key":  x.ColumnKey,
					"collation":   x.Collation.String,
				}
				if x.CharLen != nil {
					m["char_len"] = fmt.Sprintf("%d", *x.CharLen)
				}
				if x.NumPrecision != nil {
					m["num_precision"] = fmt.Sprintf("%d", *x.NumPrecision)
				}
				if x.NumScale != nil {
					m["num_scale"] = fmt.Sprintf("%d", *x.NumScale)
				}
				if x.DatetimePrecision != nil {
					m["datetime_precision"] = fmt.Sprintf("%d", *x.DatetimePrecision)
				}
				if x.Default != nil {
					m["default"] = *x.Default
				}
				return m
			}
			ma := grab(va)
			mb := grab(vb)
			keys := unique(append(keysStr(ma), keysStr(mb)...))
			for _, k := range keys {
				if ma[k] != mb[k] {
					diffs = append(diffs, diff{k, ma[k], mb[k]})
				}
			}
			if len(diffs) > 0 {
				out = append(out, fmt.Sprintf("    ~ column `%s` differs:", col))
				for _, d := range diffs {
					out = append(out, fmt.Sprintf("      - %s: A=%q B=%q", d.K, d.A, d.B))
				}
			}
		}

		// Indexes
		out = append(out, "  - indexes")
		ika := keysAny(taModel.Indexes)
		ikb := keysAny(tbModel.Indexes)
		var il []string
		for _, k := range diffOnlyIn(ika, ikb) {
			il = append(il, "    - only in A: "+k)
		}
		for _, k := range diffOnlyIn(ikb, ika) {
			il = append(il, "    + only in B: "+k)
		}
		if len(il) == 0 {
			out = append(out, "    (presence ok)")
		} else {
			out = append(out, il...)
		}
		for _, iname := range intersect(ika, ikb) {
			ia := taModel.Indexes[iname]
			ib := tbModel.Indexes[iname]
			type diff struct{ K, A, B string }
			var diffs []diff
			if ia.NonUnique != ib.NonUnique {
				diffs = append(diffs, diff{"non_unique", fmt.Sprintf("%d", ia.NonUnique), fmt.Sprintf("%d", ib.NonUnique)})
			}
			if ia.IndexType != ib.IndexType {
				diffs = append(diffs, diff{"index_type", ia.IndexType, ib.IndexType})
			}
			if strings.Join(ia.Columns, ",") != strings.Join(ib.Columns, ",") {
				diffs = append(diffs, diff{"columns", strings.Join(ia.Columns, ","), strings.Join(ib.Columns, ",")})
			}
			if len(diffs) > 0 {
				out = append(out, fmt.Sprintf("    ~ index `%s` differs:", iname))
				for _, d := range diffs {
					out = append(out, fmt.Sprintf("      - %s: A=%q B=%q", d.K, d.A, d.B))
				}
			}
		}

		// Foreign keys
		out = append(out, "  - foreign keys")
		fka := keysAny(taModel.ForeignKeys)
		fkb := keysAny(tbModel.ForeignKeys)
		var fl []string
		for _, k := range diffOnlyIn(fka, fkb) {
			fl = append(fl, "    - only in A: "+k)
		}
		for _, k := range diffOnlyIn(fkb, fka) {
			fl = append(fl, "    + only in B: "+k)
		}
		if len(fl) == 0 {
			out = append(out, "    (presence ok)")
		} else {
			out = append(out, fl...)
		}
		for _, fk := range intersect(fka, fkb) {
			xa := taModel.ForeignKeys[fk]
			xb := tbModel.ForeignKeys[fk]
			type diff struct{ K, A, B string }
			var diffs []diff
			if strings.Join(xa.Columns, ",") != strings.Join(xb.Columns, ",") {
				diffs = append(diffs, diff{"columns", strings.Join(xa.Columns, ","), strings.Join(xb.Columns, ",")})
			}
			if xa.RefTable != xb.RefTable {
				diffs = append(diffs, diff{"ref_table", xa.RefTable, xb.RefTable})
			}
			if strings.Join(xa.RefColumns, ",") != strings.Join(xb.RefColumns, ",") {
				diffs = append(diffs, diff{"ref_columns", strings.Join(xa.RefColumns, ","), strings.Join(xb.RefColumns, ",")})
			}
			if xa.OnUpdate != xb.OnUpdate {
				diffs = append(diffs, diff{"on_update", xa.OnUpdate, xb.OnUpdate})
			}
			if xa.OnDelete != xb.OnDelete {
				diffs = append(diffs, diff{"on_delete", xa.OnDelete, xb.OnDelete})
			}
			if len(diffs) > 0 {
				out = append(out, fmt.Sprintf("    ~ foreign key `%s` differs:", fk))
				for _, d := range diffs {
					out = append(out, fmt.Sprintf("      - %s: A=%q B=%q", d.K, d.A, d.B))
				}
			}
		}
	}

	// Views
	out = append(out, "\n# VIEWS")
	vka := keysAny(a.Views)
	vkb := keysAny(b.Views)
	var vl []string
	for _, k := range diffOnlyIn(vka, vkb) {
		vl = append(vl, "  - only in A: "+k)
	}
	for _, k := range diffOnlyIn(vkb, vka) {
		vl = append(vl, "  + only in B: "+k)
	}
	if len(vl) == 0 {
		out = append(out, "  (presence ok)")
	} else {
		out = append(out, vl...)
	}
	for _, v := range intersect(vka, vkb) {
		da := a.Views[v]
		db := b.Views[v]
		type diff struct{ K, A, B string }
		var diffs []diff
		if da.DefinitionMD5 != db.DefinitionMD5 {
			diffs = append(diffs, diff{"definition_md5", da.DefinitionMD5, db.DefinitionMD5})
		}
		if da.CheckOption != db.CheckOption {
			diffs = append(diffs, diff{"check_option", da.CheckOption, db.CheckOption})
		}
		if da.IsUpdatable != db.IsUpdatable {
			diffs = append(diffs, diff{"is_updatable", da.IsUpdatable, db.IsUpdatable})
		}
		if len(diffs) > 0 {
			out = append(out, fmt.Sprintf("  ~ view `%s` differs:", v))
			for _, d := range diffs {
				out = append(out, fmt.Sprintf("    - %s: A=%q B=%q", d.K, d.A, d.B))
			}
		}
	}

	// Triggers
	out = append(out, "\n# TRIGGERS")
	tka := keysAny(a.Triggers)
	tkb := keysAny(b.Triggers)
	var tl []string
	for _, k := range diffOnlyIn(tka, tkb) {
		tl = append(tl, "  - only in A: "+k)
	}
	for _, k := range diffOnlyIn(tkb, tka) {
		tl = append(tl, "  + only in B: "+k)
	}
	if len(tl) == 0 {
		out = append(out, "  (presence ok)")
	} else {
		out = append(out, tl...)
	}
	for _, t := range intersect(tka, tkb) {
		da := a.Triggers[t]
		db := b.Triggers[t]
		type diff struct{ K, A, B string }
		var diffs []diff
		if da.Event != db.Event {
			diffs = append(diffs, diff{"event", da.Event, db.Event})
		}
		if da.Table != db.Table {
			diffs = append(diffs, diff{"table", da.Table, db.Table})
		}
		if da.Timing != db.Timing {
			diffs = append(diffs, diff{"timing", da.Timing, db.Timing})
		}
		if da.BodyMD5 != db.BodyMD5 {
			diffs = append(diffs, diff{"body_md5", da.BodyMD5, db.BodyMD5})
		}
		if len(diffs) > 0 {
			out = append(out, fmt.Sprintf("  ~ trigger `%s` differs:", t))
			for _, d := range diffs {
				out = append(out, fmt.Sprintf("    - %s: A=%q B=%q", d.K, d.A, d.B))
			}
		}
	}

	// Routines
	out = append(out, "\n# ROUTINES (PROCEDURE/FUNCTION)")
	rka := keysAny(a.Routines)
	rkb := keysAny(b.Routines)
	var rl []string
	for _, k := range diffOnlyIn(rka, rkb) {
		rl = append(rl, "  - only in A: "+k)
	}
	for _, k := range diffOnlyIn(rkb, rka) {
		rl = append(rl, "  + only in B: "+k)
	}
	if len(rl) == 0 {
		out = append(out, "  (presence ok)")
	} else {
		out = append(out, rl...)
	}
	for _, r := range intersect(rka, rkb) {
		da := a.Routines[r]
		db := b.Routines[r]
		type diff struct{ K, A, B string }
		var diffs []diff
		if da.Returns.String != db.Returns.String {
			diffs = append(diffs, diff{"returns", da.Returns.String, db.Returns.String})
		}
		if da.Signature != db.Signature {
			diffs = append(diffs, diff{"signature", da.Signature, db.Signature})
		}
		if da.BodyMD5 != db.BodyMD5 {
			diffs = append(diffs, diff{"body_md5", da.BodyMD5, db.BodyMD5})
		}
		if da.SecurityType != db.SecurityType {
			diffs = append(diffs, diff{"security_type", da.SecurityType, db.SecurityType})
		}
		if da.SQLDataAccess != db.SQLDataAccess {
			diffs = append(diffs, diff{"sql_data_access", da.SQLDataAccess, db.SQLDataAccess})
		}
		if len(diffs) > 0 {
			out = append(out, fmt.Sprintf("  ~ routine `%s` differs:", r))
			for _, d := range diffs {
				out = append(out, fmt.Sprintf("    - %s: A=%q B=%q", d.K, d.A, d.B))
			}
		}
	}

	return strings.Join(out, "\n")
}

func main() {
	// Server A
	aHost := flag.String("a-host", "", "Server A host")
	aPort := flag.Int("a-port", 3306, "Server A port")
	aUser := flag.String("a-user", "", "Server A user")
	aPass := flag.String("a-pass", "", "Server A password")
	aDB := flag.String("a-db", "", "Database name on A")
	// Server B
	bHost := flag.String("b-host", "", "Server B host")
	bPort := flag.Int("b-port", 3306, "Server B port")
	bUser := flag.String("b-user", "", "Server B user")
	bPass := flag.String("b-pass", "", "Server B password")
	bDB := flag.String("b-db", "", "Database name on B")

	ignoreDefiner := flag.Bool("ignore-definer", false, "Ignore DEFINER differences (views/triggers/routines)")
	ignoreAutoInc := flag.Bool("ignore-auto-inc", false, "Ignore AUTO_INCREMENT values on tables")
	showJSON := flag.Bool("show-json", false, "Also print JSON models for A and B")

	flag.Parse()

	// Minimal validation
	for _, v := range []struct {
		name, val string
	}{
		{"a-host", *aHost}, {"a-user", *aUser}, {"a-pass", *aPass}, {"a-db", *aDB},
		{"b-host", *bHost}, {"b-user", *bUser}, {"b-pass", *bPass}, {"b-db", *bDB},
	} {
		if strings.TrimSpace(v.val) == "" {
			log.Fatalf("missing required flag --%s", v.name)
		}
	}

	aParams := ConnParams{Host: *aHost, Port: *aPort, User: *aUser, Pass: *aPass, DB: *aDB}
	bParams := ConnParams{Host: *bHost, Port: *bPort, User: *bUser, Pass: *bPass, DB: *bDB}

	// Connect
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	dbA, err := sql.Open("mysql", aParams.DSN())
	if err != nil {
		log.Fatalf("connect A: %v", err)
	}
	defer dbA.Close()

	dbB, err := sql.Open("mysql", bParams.DSN())
	if err != nil {
		log.Fatalf("connect B: %v", err)
	}
	defer dbB.Close()

	if err := dbA.PingContext(ctx); err != nil {
		log.Fatalf("ping A: %v", err)
	}
	if err := dbB.PingContext(ctx); err != nil {
		log.Fatalf("ping B: %v", err)
	}

	// Build models
	modelA, err := getSchemaModel(ctx, dbA, *aDB, *ignoreDefiner, *ignoreAutoInc)
	if err != nil {
		log.Fatalf("schema model A: %v", err)
	}
	modelB, err := getSchemaModel(ctx, dbB, *bDB, *ignoreDefiner, *ignoreAutoInc)
	if err != nil {
		log.Fatalf("schema model B: %v", err)
	}

	// Compare
	diff := compare(modelA, modelB)
	fmt.Println(diff)

	if *showJSON {
		fmt.Println("\n\n# RAW JSON MODELS (A then B)")
		a, _ := json.MarshalIndent(modelA, "", "  ")
		b, _ := json.MarshalIndent(modelB, "", "  ")
		fmt.Printf("\n%s\n\n%s\n", string(a), string(b))
	}
}

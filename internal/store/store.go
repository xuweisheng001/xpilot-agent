// Package store 是 MVP 的"记录系统"替身：用 SQLite 承载设备档案、保修矩阵、
// 备件主数据与库存。真实系统里这些来自 ERP，接口形状保持一致，替换实现即可。
package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"

	"xtool/agent-mvp/internal/cost"
	"xtool/agent-mvp/internal/encrypt"
	"xtool/agent-mvp/internal/model"
	"xtool/agent-mvp/internal/tools"
)

// Device 是设备档案。S/N 是全局唯一关联键。
type Device struct {
	SN              string    `json:"sn"`
	Model           string    `json:"model"`
	PurchaseChannel string    `json:"purchase_channel"`
	ReceiveTS       int64     `json:"receive_ts"`
	CareBound       bool      `json:"care_bound"`
	Firmware        string    `json:"firmware"`
	PowerCurve      []float64 `json:"power_curve"`
	ErrorCodes      []string  `json:"error_codes"`
	ExhaustOK       bool      `json:"exhaust_ok"`
	WaterTempC      float64   `json:"water_temp_c"`
}

// Part 是备件主数据。
type Part struct {
	SKU        string  `json:"sku"`
	Name       string  `json:"name"`
	Category   string  `json:"category"`
	UnitPrice  float64 `json:"unit_price"`
	Consumable bool    `json:"consumable"`
	Accessory  bool    `json:"accessory"`
}

// Store 封装数据库连接。支持 SQLite（测试/本地）与 PostgreSQL（生产）。
type Store struct {
	db     *sql.DB
	driver string // "sqlite" | "postgres"
}

// exec/query/queryRow 统一在出口处把占位符改写（PG 用 $N，SQLite 用 ?）。
func (s *Store) exec(ctx context.Context, q string, args ...any) (sql.Result, error) {
	if s.driver == "postgres" {
		q = rebind(q)
	}
	return s.db.ExecContext(ctx, q, args...)
}

func (s *Store) query(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	if s.driver == "postgres" {
		q = rebind(q)
	}
	return s.db.QueryContext(ctx, q, args...)
}

func (s *Store) queryRow(ctx context.Context, q string, args ...any) *sql.Row {
	if s.driver == "postgres" {
		q = rebind(q)
	}
	return s.db.QueryRowContext(ctx, q, args...)
}

func nowUnix() int64 { return time.Now().Unix() }

// Open 打开 SQLite 数据库并建表、灌种子数据（本地与测试用）。
func Open(path string) (*Store, error) { return OpenWith("sqlite", path) }

// OpenWith 按驱动打开数据库。driver: sqlite | postgres。
func OpenWith(driver, dsn string) (*Store, error) {
	var db *sql.DB
	var err error

	switch driver {
	case "", "sqlite":
		driver = "sqlite"
		db, err = sql.Open("sqlite", dsn)
	case "postgres":
		db, err = sql.Open("pgx", dsn)
	default:
		return nil, fmt.Errorf("不支持的驱动 %q（支持 sqlite / postgres）", driver)
	}
	if err != nil {
		return nil, err
	}

	if driver == "sqlite" {
		// SQLite 单文件写入会互相阻塞；并发采样同时记账会触发 database is locked
		// （见 TD-010）。串行化写入，简单且不会错。
		db.SetMaxOpenConns(1)
	} else {
		db.SetMaxOpenConns(25)
		db.SetMaxIdleConns(5)
		db.SetConnMaxLifetime(30 * time.Minute)
	}

	if err := applyMigrations(db, driver); err != nil {
		db.Close()
		return nil, err
	}
	s := &Store{db: db, driver: driver}
	if err := s.seed(context.Background()); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// Backup 备份数据库到文件。
//
// SQLite：VACUUM INTO（一致性快照，运行中可用，不阻塞读）。
// PostgreSQL：请用 pg_dump——连接池里做不了这件事，这里只返回提示。
func (s *Store) Backup(ctx context.Context, dest string) error {
	if s.driver != "sqlite" {
		return fmt.Errorf("postgres 请使用 pg_dump；此方法仅支持 sqlite")
	}
	_, err := s.exec(ctx, fmt.Sprintf("VACUUM INTO '%s'", strings.ReplaceAll(dest, "'", "''")))
	return err
}

// Close 关闭连接。
func (s *Store) Close() error { return s.db.Close() }

// SchemaVersion 返回已应用的最大迁移版本（供 cmd/migrate 与巡检使用）。
func (s *Store) SchemaVersion(ctx context.Context) (int, error) {
	var v int
	if err := s.queryRow(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&v); err != nil {
		return 0, err
	}
	return v, nil
}

// Ping 探测数据库可用性，供 /healthz 使用。
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

func (s *Store) seed(ctx context.Context) error {
	var n int
	if err := s.queryRow(ctx, `SELECT COUNT(*) FROM devices`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}

	now := time.Now().Unix()
	days := func(d int) int64 { return now - int64(d)*86400 }

	devices := []Device{
		{
			SN: "SN-M1-0001", Model: "M1", PurchaseChannel: "authorized_dtc",
			ReceiveTS: days(100), CareBound: false, Firmware: "v1.8.2",
			PowerCurve: []float64{0, 0, 0, 0}, ErrorCodes: []string{"E-LASER-01"},
			ExhaustOK: true, WaterTempC: 24.1,
		},
		{
			SN: "SN-P2-0002", Model: "P2", PurchaseChannel: "authorized_amazon",
			ReceiveTS: days(200), CareBound: true, Firmware: "v2.1.0",
			PowerCurve: []float64{0.2, 0.1, 0.0}, ErrorCodes: []string{"E-LASER-03"},
			ExhaustOK: true, WaterTempC: 41.8,
		},
		{
			// 光路正常但镜片脏：用于覆盖 MIRROR_DIRTY
			SN: "SN-M1-0004", Model: "M1", PurchaseChannel: "authorized_retail",
			ReceiveTS: days(160), CareBound: false, Firmware: "v1.9.0",
			PowerCurve: []float64{0.85, 0.9, 0.88}, ErrorCodes: []string{},
			ExhaustOK: true, WaterTempC: 23.0,
		},
		{
			// 运动轴报错：用于覆盖 AXIS_STUCK
			SN: "SN-P2-0005", Model: "P2", PurchaseChannel: "authorized_dtc",
			ReceiveTS: days(40), CareBound: true, Firmware: "v2.1.2",
			PowerCurve: []float64{0.9, 0.0, 0.9}, ErrorCodes: []string{"E-AXIS-02"},
			ExhaustOK: true, WaterTempC: 25.0,
		},
		{
			SN: "SN-F2-0003", Model: "F2", PurchaseChannel: "non_authorized_resale",
			ReceiveTS: days(30), CareBound: false, Firmware: "v0.9.1",
			PowerCurve: []float64{0.9, 0.85, 0.88}, ErrorCodes: []string{},
			ExhaustOK: false, WaterTempC: 22.0,
		},
	}
	for _, d := range devices {
		pc, _ := json.Marshal(d.PowerCurve)
		ec, _ := json.Marshal(d.ErrorCodes)
		if _, err := s.exec(ctx,
			`INSERT INTO devices(sn,model,purchase_channel,receive_ts,care_bound,firmware,power_curve,error_codes,exhaust_ok,water_temp_c)
			 VALUES(?,?,?,?,?,?,?,?,?,?)`,
			d.SN, d.Model, d.PurchaseChannel, d.ReceiveTS, boolInt(d.CareBound), d.Firmware,
			string(pc), string(ec), boolInt(d.ExhaustOK), d.WaterTempC,
		); err != nil {
			return err
		}
	}

	// 保修矩阵：按部件分级（业务背景 1.2 / 4.5.1）
	matrix := []struct {
		model, category string
		days            int
	}{
		{"M1", "main", 365}, {"M1", "laser_tube", 180}, {"M1", "mirror", 90},
		{"P2", "main", 365}, {"P2", "laser_tube", 180}, {"P2", "mirror", 90},
		{"F2", "main", 365}, {"F2", "laser_tube", 180}, {"F2", "mirror", 90},
	}
	for _, m := range matrix {
		if _, err := s.exec(ctx, `INSERT INTO warranty_days(model,category,days) VALUES(?,?,?)`,
			m.model, m.category, m.days); err != nil {
			return err
		}
	}

	// 备件主数据来自 model.KnownParts，与诊断 prompt 的"已知备件"清单同源
	for _, p := range model.KnownParts {
		if _, err := s.exec(ctx,
			`INSERT INTO parts(sku,name,category,unit_price,consumable,accessory) VALUES(?,?,?,?,?,?)`,
			p.SKU, p.Name, p.Category, p.UnitPrice, boolInt(p.Consumable), boolInt(p.Accessory),
		); err != nil {
			return err
		}
	}

	stockRows := []struct {
		sku, storeID, eta string
		qty, inTransit    int
	}{
		{"LASER_TUBE_M1", "CN-SZ", "", 8, 0},
		{"LASER_TUBE_M1", "DE-FRA", "+3w", 0, 5},
		{"MIRROR_KIT", "DE-FRA", "", 40, 0},
		{"PSU_500W", "US-LAX", "", 12, 0},
		{"EXHAUST_FAN", "DE-FRA", "", 3, 0},
	}
	for _, st := range stockRows {
		if _, err := s.exec(ctx,
			`INSERT INTO stock(sku,store_id,qty,in_transit,eta) VALUES(?,?,?,?,?)`,
			st.sku, st.storeID, st.qty, st.inTransit, st.eta,
		); err != nil {
			return err
		}
	}
	return nil
}

// AddCost 实现 cost.Sink，把一次模型调用记入台账。
func (s *Store) AddCost(ctx context.Context, e cost.Entry) error {
	if e.At.IsZero() {
		e.At = time.Now()
	}
	_, err := s.exec(ctx,
		`INSERT INTO token_ledger(case_no,agent,purpose,sample,iteration,model,
		  prompt_tok,complete_tok,cached_tok,latency_ms,at_ts) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		e.CaseNo, e.Agent, e.Purpose, e.Sample, e.Iteration, e.Model,
		e.Prompt, e.Complete, e.Cached, e.LatencyMS, e.At.Unix(),
	)
	return err
}

// CostEntries 读出全部账目（按时间正序）。
func (s *Store) CostEntries(ctx context.Context) ([]cost.Entry, error) {
	rows, err := s.query(ctx,
		`SELECT case_no,agent,purpose,sample,iteration,model,
		        prompt_tok,complete_tok,cached_tok,latency_ms,at_ts
		 FROM token_ledger ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []cost.Entry
	for rows.Next() {
		var e cost.Entry
		var ts int64
		if err := rows.Scan(&e.CaseNo, &e.Agent, &e.Purpose, &e.Sample, &e.Iteration, &e.Model,
			&e.Prompt, &e.Complete, &e.Cached, &e.LatencyMS, &ts); err != nil {
			return nil, err
		}
		e.At = time.Unix(ts, 0)
		out = append(out, e)
	}
	return out, rows.Err()
}

// AuditEntry 是一条审计记录。
type AuditEntry struct {
	Actor     string // 谁（subject 或 role:token 前缀，不存完整 token）
	Action    string // 做了什么，如 workorder.create
	Resource  string // 对象，如 case_no
	Result    string // ok / denied / error
	Meta      string // 附加上下文（JSON 或摘要）
	AtTS      int64
	IP        string // 客户端 IP（X-Forwarded-For 首段或 RemoteAddr）
	UA        string // User-Agent
	RequestID string // 与访问日志/trace 串起来的 request id
}

// auditMu 串行化审计写入：哈希链要求"读上一条 hash → 算 → 写"是原子的。
var auditMu sync.Mutex

// auditHash 计算一条审计的哈希：prev || 各字段。任何字段被改都会让后续哈希对不上。
func auditHash(prev string, e AuditEntry) string {
	h := sha256.New()
	h.Write([]byte(prev))
	for _, f := range []string{e.Actor, e.Action, e.Resource, e.Result, e.Meta,
		strconv.FormatInt(e.AtTS, 10), e.IP, e.UA, e.RequestID} {
		h.Write([]byte{0})
		h.Write([]byte(f))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// AddAudit 写一条审计记录，并接到哈希链尾部。
func (s *Store) AddAudit(ctx context.Context, e AuditEntry) error {
	if e.AtTS == 0 {
		e.AtTS = time.Now().Unix()
	}
	auditMu.Lock()
	defer auditMu.Unlock()

	var prev string
	err := s.queryRow(ctx, `SELECT COALESCE(hash,'') FROM audit_log ORDER BY id DESC LIMIT 1`).Scan(&prev)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	sum := auditHash(prev, e)
	_, err = s.exec(ctx,
		`INSERT INTO audit_log(actor,action,resource,result,meta,at_ts,prev_hash,hash,ip,ua,request_id)
		 VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		e.Actor, e.Action, e.Resource, e.Result, e.Meta, e.AtTS, prev, sum, e.IP, e.UA, e.RequestID)
	return err
}

// VerifyAuditChain 沿哈希链校验全部审计记录。
// 返回第一条对不上的记录的行号（从 1 开始）；全部正常返回 0。
func (s *Store) VerifyAuditChain(ctx context.Context) (int, error) {
	// 已归档过的部分：链从锚点（最后一条被归档记录的 hash）继续。
	// 必须在打开 rows 之前查——SQLite 单连接，rows 未关时再发查询会死等。
	var prev string
	if err := s.queryRow(ctx, `SELECT last_hash FROM audit_archive_meta WHERE id=1`).Scan(&prev); err != nil && err != sql.ErrNoRows {
		return 0, err
	}

	rows, err := s.query(ctx,
		`SELECT actor,action,resource,result,COALESCE(meta,''),at_ts,COALESCE(prev_hash,''),COALESCE(hash,''),
		        COALESCE(ip,''),COALESCE(ua,''),COALESCE(request_id,'')
		 FROM audit_log ORDER BY id`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	var n int
	for rows.Next() {
		n++
		var e AuditEntry
		var p, h string
		if err := rows.Scan(&e.Actor, &e.Action, &e.Resource, &e.Result, &e.Meta, &e.AtTS, &p, &h,
			&e.IP, &e.UA, &e.RequestID); err != nil {
			return 0, err
		}
		if p != prev || h != auditHash(prev, e) {
			return n, nil
		}
		prev = h
	}
	return 0, rows.Err()
}

func (s *Store) ListAudits(ctx context.Context, limit int) ([]AuditEntry, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.query(ctx,
		`SELECT actor,action,resource,result,COALESCE(meta,''),at_ts,
		        COALESCE(ip,''),COALESCE(ua,''),COALESCE(request_id,'')
		 FROM audit_log ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []AuditEntry
	for rows.Next() {
		var e AuditEntry
		if err := rows.Scan(&e.Actor, &e.Action, &e.Resource, &e.Result, &e.Meta, &e.AtTS,
			&e.IP, &e.UA, &e.RequestID); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// CaseMemory 是一条沉淀下来的历史工单（情景记忆）。
type CaseMemory struct {
	CaseNo      string
	SN          string
	Model       string
	FaultCode   string
	Description string
	Resolution  string
	CreatedTS   int64
}

// SaveCaseMemory 把结案的工单写入情景记忆。重复 case_no 会覆盖。
// 描述与结案摘要可能含 PII，落库前过一层列级加密（encrypt.Default）。
func (s *Store) SaveCaseMemory(ctx context.Context, c CaseMemory) error {
	if c.CreatedTS == 0 {
		c.CreatedTS = time.Now().Unix()
	}
	c.Description = encrypt.Encrypt(c.Description)
	c.Resolution = encrypt.Encrypt(c.Resolution)
	_, err := s.exec(ctx,
		`INSERT INTO case_memory(case_no,sn,model,fault_code,description,resolution,created_ts)
		 VALUES(?,?,?,?,?,?,?)
		 ON CONFLICT(case_no) DO UPDATE SET
		   fault_code=excluded.fault_code, description=excluded.description,
		   resolution=excluded.resolution`,
		c.CaseNo, c.SN, c.Model, c.FaultCode, c.Description, c.Resolution, c.CreatedTS,
	)
	return err
}

// ListCaseMemory 取出情景记忆（按时间倒序）。
func (s *Store) ListCaseMemory(ctx context.Context, limit int) ([]CaseMemory, error) {
	if limit <= 0 {
		limit = 500
	}
	rows, err := s.query(ctx,
		`SELECT case_no,sn,model,fault_code,description,COALESCE(resolution,''),created_ts
		 FROM case_memory ORDER BY created_ts DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []CaseMemory
	for rows.Next() {
		var c CaseMemory
		if err := rows.Scan(&c.CaseNo, &c.SN, &c.Model, &c.FaultCode,
			&c.Description, &c.Resolution, &c.CreatedTS); err != nil {
			return nil, err
		}
		if c.Description, err = encrypt.Decrypt(c.Description); err != nil {
			return nil, err
		}
		if c.Resolution, err = encrypt.Decrypt(c.Resolution); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Device 读取设备档案。
func (s *Store) Device(ctx context.Context, sn string) (Device, error) {
	var d Device
	var care, exhaust int
	var pc, ec string
	err := s.queryRow(ctx,
		`SELECT sn,model,purchase_channel,receive_ts,care_bound,firmware,power_curve,error_codes,exhaust_ok,water_temp_c
		 FROM devices WHERE sn=?`, sn,
	).Scan(&d.SN, &d.Model, &d.PurchaseChannel, &d.ReceiveTS, &care, &d.Firmware, &pc, &ec, &exhaust, &d.WaterTempC)
	if err != nil {
		return Device{}, fmt.Errorf("设备 %s 不存在: %w", sn, err)
	}
	d.CareBound = care == 1
	d.ExhaustOK = exhaust == 1
	_ = json.Unmarshal([]byte(pc), &d.PowerCurve)
	_ = json.Unmarshal([]byte(ec), &d.ErrorCodes)
	return d, nil
}

// DeviceLogs 实现 tools.Backend。
func (s *Store) DeviceLogs(ctx context.Context, sn string) (tools.DeviceLog, error) {
	d, err := s.Device(ctx, sn)
	if err != nil {
		return tools.DeviceLog{}, err
	}
	return tools.DeviceLog{
		SN:         d.SN,
		Firmware:   d.Firmware,
		PowerCurve: d.PowerCurve,
		ErrorCodes: d.ErrorCodes,
		ExhaustOK:  d.ExhaustOK,
		WaterTempC: d.WaterTempC,
	}, nil
}

// Stock 实现 tools.Backend。
func (s *Store) Stock(ctx context.Context, sku string) ([]tools.StockInfo, error) {
	rows, err := s.query(ctx, `SELECT sku,store_id,qty,in_transit,COALESCE(eta,'') FROM stock WHERE sku=?`, sku)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []tools.StockInfo
	for rows.Next() {
		var si tools.StockInfo
		if err := rows.Scan(&si.SKU, &si.StoreID, &si.Qty, &si.InTransit, &si.ETA); err != nil {
			return nil, err
		}
		out = append(out, si)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("SKU %s 不在库存主数据", sku)
	}
	return out, rows.Err()
}

// WarrantyDays 查询某机型某部件类别的保修天数。
func (s *Store) WarrantyDays(ctx context.Context, model, category string) (int, bool, error) {
	var days int
	err := s.queryRow(ctx, `SELECT days FROM warranty_days WHERE model=? AND category=?`, model, category).Scan(&days)
	if err == sql.ErrNoRows {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return days, true, nil
}

// Part 查询备件主数据。返回 false 表示 BOM 里没有这个 SKU——
// 这是"不得推测 BOM 外备件"的物理依据。
func (s *Store) Part(ctx context.Context, sku string) (Part, bool, error) {
	var p Part
	var cons, acc int
	err := s.queryRow(ctx, `SELECT sku,name,category,unit_price,consumable,accessory FROM parts WHERE sku=?`, sku).
		Scan(&p.SKU, &p.Name, &p.Category, &p.UnitPrice, &cons, &acc)
	if err == sql.ErrNoRows {
		return Part{}, false, nil
	}
	if err != nil {
		return Part{}, false, err
	}
	p.Consumable = cons == 1
	p.Accessory = acc == 1
	return p, true, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

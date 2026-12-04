// Command aq is the CLI for the approximate query engine.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"aqengine/internal/datagen"
	"aqengine/internal/engine"
	"aqengine/internal/selftest"
	"aqengine/internal/web"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd := os.Args[1]
	args := os.Args[2:]
	var err error
	switch cmd {
	case "gen":
		err = cmdGen(args)
	case "sample":
		err = cmdSample(args)
	case "query":
		err = cmdQuery(args)
	case "exact":
		err = cmdExact(args)
	case "selftest":
		err = cmdSelfTest(args)
	case "ingest":
		err = cmdIngest(args)
	case "serve":
		err = cmdServe(args)
	case "info":
		err = cmdInfo(args)
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `aq - 近似查询引擎

用法: aq <命令> [参数]
  gen       生成本地列式大表（固定种子、强倾斜）
  sample    为全表构建分层蓄水池样本
  query     近似查询（可给误差或时间预算），输出逐轮收窄的 JSON
  exact     全表精确查询（对照基准）
  selftest  随机生成数百条查询，校验置信区间覆盖率
  ingest    模拟新数据流入并更新样本（误差保证不变）
  serve     启动网页服务
  info      打印表与样本概况
`)
}

func dataDir(fs *flag.FlagSet) string {
	d := fs.Lookup("data").Value.String()
	if d == "" {
		d = "data"
	}
	return d
}

func cmdGen(args []string) error {
	fs := flag.NewFlagSet("gen", flag.ExitOnError)
	dir := fs.String("data", "data", "数据目录")
	sales := fs.Int64("sales", 20_000_000, "sales 表行数")
	inbound := fs.Int64("inbound", 4_000_000, "inbound 表行数")
	seed := fs.Uint64("seed", 20251205, "固定随机种子")
	shard := fs.Int64("shard", 1_000_000, "每个分片行数")
	_ = fs.Parse(args)
	cfg := datagen.Config{
		Dir: *dir, SalesRows: *sales, InboundRows: *inbound, Seed: *seed, ShardRows: *shard,
		Progress: func(stage string, done, total int64) {
			fmt.Printf("\rgen %-8s %d/%d (%.1f%%)", stage, done, total, 100*float64(done)/float64(total))
		},
	}
	if err := datagen.Generate(cfg); err != nil {
		return err
	}
	fmt.Println("\n生成完成:", *dir)
	return nil
}

func cmdSample(args []string) error {
	fs := flag.NewFlagSet("sample", flag.ExitOnError)
	dir := fs.String("data", "data", "数据目录")
	seed := fs.Uint64("seed", 777, "采样种子")
	_ = fs.Parse(args)
	e, err := engine.Open(*dir)
	if err != nil {
		return err
	}
	defer e.Close()
	ss, err := engine.CreateOrOpenSampleStore(filepath.Join(*dir, "samples", "sales"),
		engine.TblSales, engine.SalesRecSize, engine.SalesSampleFields)
	if err != nil {
		return err
	}
	if err := ss.BuildFromTable(e.SalesTable(), engine.ColYear, engine.ColTown, *seed, func(done, total int64) {
		fmt.Printf("\rsample sales %d/%d (%.1f%%)", done, total, 100*float64(done)/float64(total))
	}); err != nil {
		return err
	}
	fmt.Println()
	is, err := engine.CreateOrOpenSampleStore(filepath.Join(*dir, "samples", "inbound"),
		engine.TblInbound, engine.InboundRecSize, engine.InboundSampleFields)
	if err != nil {
		return err
	}
	if err := is.BuildFromTable(e.InboundTable(), engine.ColInYear, engine.ColInTown, *seed^1, func(done, total int64) {
		fmt.Printf("\rsample inbound %d/%d (%.1f%%)", done, total, 100*float64(done)/float64(total))
	}); err != nil {
		return err
	}
	fmt.Println("\n样本构建完成")
	return nil
}

func openEngine(dir string) (*engine.Engine, error) { return engine.Open(dir) }

func cmdQuery(args []string) error {
	fs := flag.NewFlagSet("query", flag.ExitOnError)
	dir := fs.String("data", "data", "数据目录")
	rel := fs.Float64("rel-err", 0, "可接受相对误差半宽(%)，0 表示不限制")
	abs := fs.Float64("abs-err", 0, "可接受绝对误差半宽，0 表示不限制")
	deadline := fs.Int64("deadline-ms", 0, "时间预算(毫秒)，0 表示不限制")
	conf := fs.Float64("confidence", 0.95, "置信水平")
	pretty := fs.Bool("pretty", false, "格式化输出")
	_ = fs.Parse(args)
	if fs.NArg() < 1 {
		return fmt.Errorf("用法: aq query [参数] \"SQL\"")
	}
	e, err := openEngine(*dir)
	if err != nil {
		return err
	}
	defer e.Close()
	req := engine.ApproxRequest{SQL: fs.Arg(0), Confidence: *conf, MaxRelErr: *rel, MaxAbsErr: *abs, DeadlineMS: *deadline}
	res, err := e.RunApprox(req, nil)
	if err != nil {
		return err
	}
	return printJSON(res, *pretty)
}

func cmdExact(args []string) error {
	fs := flag.NewFlagSet("exact", flag.ExitOnError)
	dir := fs.String("data", "data", "数据目录")
	pretty := fs.Bool("pretty", false, "格式化输出")
	_ = fs.Parse(args)
	if fs.NArg() < 1 {
		return fmt.Errorf("用法: aq exact [参数] \"SQL\"")
	}
	e, err := openEngine(*dir)
	if err != nil {
		return err
	}
	defer e.Close()
	res, err := e.RunExact(fs.Arg(0))
	if err != nil {
		return err
	}
	return printJSON(res, *pretty)
}

func cmdSelfTest(args []string) error {
	fs := flag.NewFlagSet("selftest", flag.ExitOnError)
	dir := fs.String("data", "data", "数据目录")
	n := fs.Int("queries", 300, "随机查询条数（含固定用例）")
	seed := fs.Uint64("seed", 424242, "查询生成种子")
	conf := fs.Float64("confidence", 0.95, "声称的置信水平")
	rel := fs.Float64("rel-err", 5, "误差预算半宽(%)；0 时用固定轮数")
	out := fs.String("out", "", "可选：把明细 JSON 写到该文件")
	_ = fs.Parse(args)
	e, err := openEngine(*dir)
	if err != nil {
		return err
	}
	defer e.Close()
	t0 := time.Now()
	rep, err := selftest.Run(e, selftest.Options{NumQueries: *n, Seed: *seed, Confidence: *conf, MaxRelErr: *rel})
	if err != nil {
		return err
	}
	printReport(rep, time.Since(t0))
	if *out != "" {
		raw, _ := json.MarshalIndent(rep, "", "  ")
		if err := os.WriteFile(*out, raw, 0o644); err != nil {
			return err
		}
		fmt.Println("明细已写入", *out)
	}
	if !rep.Pass {
		os.Exit(3)
	}
	return nil
}

func cmdIngest(args []string) error {
	fs := flag.NewFlagSet("ingest", flag.ExitOnError)
	dir := fs.String("data", "data", "数据目录")
	n := fs.Int("rows", 200_000, "模拟流入行数")
	seed := fs.Uint64("seed", 99, "生成种子")
	_ = fs.Parse(args)
	e, err := openEngine(*dir)
	if err != nil {
		return err
	}
	defer e.Close()
	rows := web.MakeIngestRows(*n, *seed)
	added, err := e.IngestSales(rows, *seed)
	if err != nil {
		return err
	}
	fmt.Printf("已摄取 %d 行；样本已按超几何合并更新，误差保证不变\n", added)
	return nil
}

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	dir := fs.String("data", "data", "数据目录")
	addr := fs.String("addr", ":8080", "监听地址")
	_ = fs.Parse(args)
	e, err := openEngine(*dir)
	if err != nil {
		return err
	}
	defer e.Close()
	return web.Serve(e, *addr)
}

func cmdInfo(args []string) error {
	fs := flag.NewFlagSet("info", flag.ExitOnError)
	dir := fs.String("data", "data", "数据目录")
	_ = fs.Parse(args)
	e, err := openEngine(*dir)
	if err != nil {
		return err
	}
	defer e.Close()
	fmt.Printf("sales 行数:   %d\n", e.SalesRows())
	fmt.Printf("inbound 行数: %d\n", e.InboundRows())
	fmt.Printf("sales 样本:   %d 行 (%.3f%%)\n", e.SalesSampleRows(), 100*float64(e.SalesSampleRows())/float64(e.SalesRows()))
	fmt.Printf("inbound 样本: %d 行 (%.3f%%)\n", e.InboundSampleRows(), 100*float64(e.InboundSampleRows())/float64(e.InboundRows()))
	return nil
}

func printJSON(v any, pretty bool) error {
	enc := json.NewEncoder(os.Stdout)
	if pretty {
		enc.SetIndent("", "  ")
	}
	return enc.Encode(v)
}

func printReport(r *selftest.Report, wall time.Duration) {
	fmt.Println("================ 自测报告 ================")
	fmt.Printf("查询数(可测): %d   正确拒绝的 MIN/MAX: %d   失败: %d\n", r.Queries, r.UnsupportedOK, len(r.FailedParse))
	fmt.Printf("区间总数: %d  命中: %d  经验覆盖率: %.2f%%  Wilson 下界: %.2f%% (声称 %.0f%%)\n",
		r.Intervals, r.Covered, pct(r.Covered, r.Intervals), 100*r.WilsonLow, 100*r.Confidence)
	fmt.Printf("小分组区间: %d  命中: %d  覆盖率: %.2f%%  Wilson 下界: %.2f%%\n",
		r.SmallIntervals, r.SmallCovered, pct(r.SmallCovered, r.SmallIntervals), 100*r.SmallWilsonLow)
	fmt.Printf("精确存在但近似缺失的分组: %d   不可测(NaN): %d\n", r.MissedGroups, r.Excluded)
	fmt.Printf("每组读取比例: 中位 %.3f%%  均值 %.3f%%  最大 %.3f%%\n", r.ReadFracP50, r.ReadFracMean, r.ReadFracMax)
	fmt.Printf("近似查询平均耗时: %.1f ms   总墙钟: %s\n", r.ElapsedMSMean, wall.Round(time.Millisecond))
	fmt.Println("---------------- 分类型 ----------------")
	_ = sortStrings
	for _, s := range r.KindBreakdown() {
		fmt.Printf("%-22s 区间 %5d 覆盖 %6.2f%% | 小分组 %4d 覆盖 %6.2f%% | 缺失 %d\n",
			s.Kind, s.Intervals, pct(s.Covered, s.Intervals), s.SmallInt, pct(s.SmallCov, s.SmallInt), s.Missed)
	}
	if len(r.FailedParse) > 0 {
		fmt.Println("---------------- 失败用例（前 10 条）----------------")
		for i, f := range r.FailedParse {
			if i >= 10 {
				break
			}
			fmt.Println(" -", f)
		}
	}
	fmt.Println("-----------------------------------------")
	if r.Pass {
		fmt.Println("结论: 通过 ✅", r.PassReason)
	} else {
		fmt.Println("结论: 不通过 ❌", r.PassReason)
	}
}

func pct(a, b int) float64 {
	if b == 0 {
		return 0
	}
	return 100 * float64(a) / float64(b)
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j-1] > s[j]; j-- {
			s[j-1], s[j] = s[j], s[j-1]
		}
	}
}

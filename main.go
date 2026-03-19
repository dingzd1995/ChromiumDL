package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// 调试开关，true 时输出 ZIP 解析详情
const debug = false

// ── 平台配置 ──────────────────────────────────────────────

// Platform 描述一个目标平台的 GCS 路径和版本号提取方式
type Platform struct {
	Name   string // 显示名称
	Prefix string // GCS 存储桶前缀，如 Win_x64
	Zip    string // ZIP 文件名，如 chrome-win.zip
	Mode   string // 版本提取模式：manifest | mac_path | linux
}

// platforms 支持的平台列表，key 为用户输入的数字
var platforms = map[string]Platform{
	"1": {Name: "Windows", Prefix: "Win_x64", Zip: "chrome-win.zip", Mode: "manifest"},
	"2": {Name: "Mac M系列", Prefix: "Mac_Arm", Zip: "chrome-mac.zip", Mode: "mac_path"},
	"3": {Name: "Mac Intel", Prefix: "Mac", Zip: "chrome-mac.zip", Mode: "mac_path"},
	"4": {Name: "Linux", Prefix: "Linux_x64", Zip: "chrome-linux.zip", Mode: "linux"},
}

// API 和存储桶地址常量
const (
	dashAPI     = "https://chromiumdash.appspot.com/fetch_milestones"
	gcsJSON     = "https://www.googleapis.com/storage/v1/b/chromium-browser-snapshots/o"
	gcsDownload = "https://www.googleapis.com/download/storage/v1/b/chromium-browser-snapshots/o"
)

// 全局 HTTP 客户端，统一超时设置
var client = &http.Client{Timeout: 30 * time.Second}

// ── HTTP 工具 ─────────────────────────────────────────────

// httpGet 发送 GET 请求，支持附加 query 参数，返回响应体字节
func httpGet(rawURL string, params map[string]string) ([]byte, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	if params != nil {
		q := u.Query()
		for k, v := range params {
			q.Set(k, v)
		}
		u.RawQuery = q.Encode()
	}
	resp, err := client.Get(u.String())
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, u.String())
	}
	return io.ReadAll(resp.Body)
}

// httpGetRange 发送带 Range 头的 GET 请求，返回指定字节范围的数据
// 服务器需返回 206 Partial Content，否则报错
func httpGetRange(rawURL string, start, end int64) ([]byte, error) {
	req, err := http.NewRequest("GET", rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 206 {
		return nil, fmt.Errorf("Range 请求返回 %d（非 206）", resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

// probeRange 探测服务器是否支持 Range 请求，并从 Content-Range 头解析文件总大小
func probeRange(rawURL string) (int64, error) {
	req, err := http.NewRequest("GET", rawURL, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Range", "bytes=0-21")
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	if resp.StatusCode != 206 {
		return 0, fmt.Errorf("服务器不支持 Range 请求（状态码 %d）", resp.StatusCode)
	}
	// Content-Range 格式：bytes 0-21/总大小
	cr := resp.Header.Get("Content-Range")
	parts := strings.Split(cr, "/")
	if len(parts) != 2 {
		return 0, fmt.Errorf("Content-Range 格式异常: %s", cr)
	}
	return strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
}

// ── Branch Position 查询 ──────────────────────────────────

// getBranchPos 查询指定大版本号对应的 Chromium 主分支提交位置
// 接口：https://chromiumdash.appspot.com/fetch_milestones?mstone=139
func getBranchPos(major int) (int64, error) {
	body, err := httpGet(dashAPI, map[string]string{"mstone": strconv.Itoa(major)})
	if err != nil {
		return 0, err
	}
	var data []map[string]any
	if err := json.Unmarshal(body, &data); err != nil {
		return 0, err
	}
	if len(data) == 0 {
		return 0, fmt.Errorf("未找到 M%d 的 milestone 数据", major)
	}
	val, ok := data[0]["chromium_main_branch_position"]
	if !ok || val == nil {
		return 0, fmt.Errorf("M%d 无 chromium_main_branch_position", major)
	}
	// JSON number 默认反序列化为 float64
	switch v := val.(type) {
	case float64:
		return int64(v), nil
	case string:
		return strconv.ParseInt(v, 10, 64)
	}
	return 0, fmt.Errorf("chromium_main_branch_position 类型未知: %T", val)
}

// ── GCS 文件夹列表 ────────────────────────────────────────

// gcsListResp 是 GCS 列举对象接口的响应结构
type gcsListResp struct {
	Prefixes      []string `json:"prefixes"`
	NextPageToken string   `json:"nextPageToken"`
}

// isDigit 判断字符串是否全为数字
func isDigit(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return len(s) > 0
}

// listFolders 在 GCS 中列举指定前缀下的文件夹，
// 只保留长度等于 posLen 且全为数字的文件夹名
func listFolders(prefix, searchPrefix string, posLen int) ([]string, error) {
	params := map[string]string{
		"prefix":     prefix + "/" + searchPrefix,
		"delimiter":  "/",
		"maxResults": "500",
		"fields":     "prefixes,nextPageToken",
	}
	var folders []string
	for {
		body, err := httpGet(gcsJSON, params)
		if err != nil {
			return nil, err
		}
		var resp gcsListResp
		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, err
		}
		for _, p := range resp.Prefixes {
			// p 形如 "Win_x64/1477600/"，取最后一段
			name := strings.TrimSuffix(p, "/")
			name = name[strings.LastIndex(name, "/")+1:]
			// 严格过滤：位数必须与 branchPos 完全相同，防止匹配到旧版本
			if len(name) == posLen && isDigit(name) {
				folders = append(folders, name)
			}
		}
		if resp.NextPageToken == "" {
			break
		}
		params["pageToken"] = resp.NextPageToken
	}
	return folders, nil
}

// listCandidateFolders 列出 branchPos 附近的候选文件夹（Windows/Mac 用）
// 策略：去掉 branchPos 后两位作为搜索前缀，匹配后两位不同的构建
// 结果降序排列，优先最新构建
func listCandidateFolders(prefix string, branchPos int64) ([]string, error) {
	posStr := strconv.FormatInt(branchPos, 10)
	posLen := len(posStr)
	srchPrefix := posStr[:len(posStr)-2] // 去掉后两位
	folders, err := listFolders(prefix, srchPrefix, posLen)
	if err != nil {
		return nil, err
	}
	sort.Sort(sort.Reverse(sort.StringSlice(folders)))
	return folders, nil
}

// listFoldersInRange 列出 (posMin, posMax] 范围内的文件夹（Linux 推断模式用）
// posMin 为上一大版本的 branchPos，posMax 为当前大版本的 branchPos
func listFoldersInRange(prefix string, posMin, posMax int64) ([]string, error) {
	posStr := strconv.FormatInt(posMax, 10)
	posLen := len(posStr)
	srchPrefix := posStr[:len(posStr)-2]
	all, err := listFolders(prefix, srchPrefix, posLen)
	if err != nil {
		return nil, err
	}
	var filtered []string
	for _, f := range all {
		n, _ := strconv.ParseInt(f, 10, 64)
		if n > posMin && n <= posMax {
			filtered = append(filtered, f)
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(filtered)))
	return filtered, nil
}

// ── ZIP URL 获取 ──────────────────────────────────────────

// getZipURL 查询 GCS 对象元数据，返回带 generation 参数的完整下载 URL
// 若对象不存在（404）返回空字符串
func getZipURL(prefix, folder, zipName string) (string, error) {
	objectPath := prefix + "/" + folder + "/" + zipName
	encoded := url.PathEscape(objectPath)
	body, err := httpGet(gcsJSON+"/"+encoded, nil)
	if err != nil {
		if strings.Contains(err.Error(), "HTTP 404") {
			return "", nil
		}
		return "", err
	}
	var data map[string]any
	if err := json.Unmarshal(body, &data); err != nil {
		return "", err
	}
	generation, _ := data["generation"].(string)
	return gcsDownload + "/" + encoded + "?generation=" + generation + "&alt=media", nil
}

// ── ZIP Central Directory 解析 ────────────────────────────

// readUint16LE 从字节切片读取小端序 uint16
func readUint16LE(b []byte) uint16 {
	return uint16(b[0]) | uint16(b[1])<<8
}

// readUint32LE 从字节切片读取小端序 uint32
func readUint32LE(b []byte) uint32 {
	return uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 | uint32(b[3])<<24
}

// walkZipEntries 通过 Range 请求只下载 ZIP 末尾的 Central Directory，
// 遍历其中每个文件名并调用 fn 回调。fn 返回 true 时提前终止遍历。
// 整个过程不下载 ZIP 本体，对大文件（如 300MB）极为高效。
func walkZipEntries(zipURL string, fn func(filename string) bool) error {
	// 探测文件总大小
	totalSize, err := probeRange(zipURL)
	if err != nil {
		return err
	}
	if debug {
		fmt.Printf("        ZIP 大小: %.1f MB\n", float64(totalSize)/1024/1024)
	}

	// 读取末尾 22 字节：End of Central Directory（EOCD）
	eocd, err := httpGetRange(zipURL, totalSize-22, totalSize-1)
	if err != nil {
		return err
	}
	if !bytes.HasPrefix(eocd, []byte("PK\x05\x06")) {
		// ZIP 可能带有注释，EOCD 不在最后 22 字节，最多往前扩展 64KB 搜索
		eocd, err = httpGetRange(zipURL, totalSize-65536, totalSize-1)
		if err != nil {
			return err
		}
		idx := bytes.LastIndex(eocd, []byte("PK\x05\x06"))
		if idx == -1 {
			return fmt.Errorf("未找到 EOCD 签名")
		}
		eocd = eocd[idx:]
	}

	// 从 EOCD 解析 Central Directory 的偏移和大小
	// EOCD 格式: signature(4) disk(2)*4 cd_size(4) cd_offset(4) comment_len(2)
	cdSize := int64(readUint32LE(eocd[12:]))
	cdOffset := int64(readUint32LE(eocd[16:]))
	if debug {
		fmt.Printf("        CD offset=%d, size=%.1f KB\n", cdOffset, float64(cdSize)/1024)
	}

	// 只下载 Central Directory 数据段
	cdData, err := httpGetRange(zipURL, cdOffset, cdOffset+cdSize-1)
	if err != nil {
		return err
	}

	// 逐条解析 Central Directory 条目，提取文件名
	pos := 0
	for pos < len(cdData) {
		if pos+4 > len(cdData) || string(cdData[pos:pos+4]) != "PK\x01\x02" {
			break
		}
		if pos+46 > len(cdData) {
			break
		}
		fnameLen := int(readUint16LE(cdData[pos+28:]))
		extraLen := int(readUint16LE(cdData[pos+30:]))
		commentLen := int(readUint16LE(cdData[pos+32:]))
		nameEnd := pos + 46 + fnameLen
		if nameEnd > len(cdData) {
			break
		}
		filename := string(cdData[pos+46 : nameEnd])
		if debug {
			fmt.Printf("        文件: %s\n", filename)
		}
		// 回调，返回 true 表示找到目标，提前退出
		if fn(filename) {
			return nil
		}
		pos += 46 + fnameLen + extraLen + commentLen
	}
	return nil
}

// ── 版本号提取 ────────────────────────────────────────────

var (
	// Windows：从 .manifest 文件名中提取，如 139.0.7258.0.manifest
	reManifest = regexp.MustCompile(`(\d+\.\d+\.\d+\.\d+)\.manifest`)
	// Mac：从路径中提取，如 .../Versions/139.0.7258.0/...
	reMacPath = regexp.MustCompile(`Versions/(\d+\.\d+\.\d+\.\d+)/`)
)

// getVersionManifest 从 ZIP 文件列表中找 .manifest 文件名提取版本号（Windows）
func getVersionManifest(zipURL string) (string, error) {
	var version string
	err := walkZipEntries(zipURL, func(filename string) bool {
		if m := reManifest.FindStringSubmatch(filename); m != nil {
			version = m[1]
			return true
		}
		return false
	})
	return version, err
}

// getVersionMacPath 从 ZIP 文件路径中匹配 Versions/x.x.x.x/ 提取版本号（Mac）
func getVersionMacPath(zipURL string) (string, error) {
	var version string
	err := walkZipEntries(zipURL, func(filename string) bool {
		if m := reMacPath.FindStringSubmatch(filename); m != nil {
			version = m[1]
			return true
		}
		return false
	})
	return version, err
}

// ── 构建结果 ──────────────────────────────────────────────

// BuildResult 保存一次成功查询的结果
type BuildResult struct {
	Version string // 完整版本号，如 139.0.7258.0
	Folder  string // GCS 文件夹名（即构建号）
	URL     string // 完整下载链接
}

// ── 单平台查询 ────────────────────────────────────────────

// findChromiumBuild 查找指定平台下大版本号匹配的最新夜间构建
// Linux 使用推断模式（branch_pos 范围过滤），Windows/Mac 验证版本号
func findChromiumBuild(major int, p Platform, branchPos, branchPosPrev int64) (*BuildResult, error) {
	// Linux 推断模式：不验证版本号，直接取 (branchPosPrev, branchPos] 范围内最新构建
	if p.Mode == "linux" {
		fmt.Printf("    推断模式：查找 branch_pos 在 (%d, %d] 的构建...\n", branchPosPrev, branchPos)
		folders, err := listFoldersInRange(p.Prefix, branchPosPrev, branchPos)
		if err != nil {
			return nil, err
		}
		if len(folders) == 0 {
			fmt.Println("    未找到范围内的文件夹")
			return nil, nil
		}
		fmt.Printf("    找到 %d 个候选，取最新一个...\n", len(folders))
		for _, folder := range folders {
			zipURL, err := getZipURL(p.Prefix, folder, p.Zip)
			if err != nil {
				return nil, err
			}
			if zipURL == "" {
				fmt.Printf("    [%s] 无 %s，跳过\n", folder, p.Zip)
				continue
			}
			fmt.Printf("    [%s] ✓ 找到 %s\n", folder, p.Zip)
			return &BuildResult{
				Version: fmt.Sprintf("M%d 推断（构建号 %s）", major, folder),
				Folder:  folder,
				URL:     zipURL,
			}, nil
		}
		return nil, nil
	}

	// Windows/Mac 验证模式：从最新构建开始，逐一读取版本号验证大版本是否匹配
	folders, err := listCandidateFolders(p.Prefix, branchPos)
	if err != nil {
		return nil, err
	}
	if len(folders) == 0 {
		fmt.Println("    未找到任何候选文件夹")
		return nil, nil
	}
	fmt.Printf("    找到 %d 个候选文件夹，从最新开始验证...\n", len(folders))

	for _, folder := range folders {
		zipURL, err := getZipURL(p.Prefix, folder, p.Zip)
		if err != nil {
			return nil, err
		}
		if zipURL == "" {
			fmt.Printf("    [%s] 无 %s，跳过\n", folder, p.Zip)
			continue
		}

		var version string
		switch p.Mode {
		case "manifest":
			version, err = getVersionManifest(zipURL)
		case "mac_path":
			version, err = getVersionMacPath(zipURL)
		}
		if err != nil {
			fmt.Printf("    [%s] 读取版本号失败: %v，跳过\n", folder, err)
			continue
		}
		if version == "" {
			fmt.Printf("    [%s] 未找到版本号，跳过\n", folder)
			continue
		}

		// 只比较大版本号
		parts := strings.SplitN(version, ".", 2)
		verMajor, _ := strconv.Atoi(parts[0])
		if verMajor == major {
			fmt.Printf("    [%s] ✓ 版本匹配 → %s\n", folder, version)
			return &BuildResult{Version: version, Folder: folder, URL: zipURL}, nil
		}
		fmt.Printf("    [%s] 大版本不符（%s），忽略\n", folder, version)
	}
	return nil, nil
}

// ── 交互输入 ──────────────────────────────────────────────

// input 打印提示并读取一行用户输入
func input(prompt string) string {
	fmt.Print(prompt)
	var s string
	fmt.Scanln(&s)
	return strings.TrimSpace(s)
}

// selectMajor 提示用户输入大版本号，校验合法性
func selectMajor() int {
	for {
		raw := input("请输入 Chromium 大版本号（如 139）: ")
		n, err := strconv.Atoi(raw)
		if err == nil && n > 0 {
			return n
		}
		fmt.Println("  请输入有效的正整数版本号")
	}
}

// selectPlatforms 提示用户选择平台，支持多选和全选
func selectPlatforms() []string {
	fmt.Println("\n请选择平台（可输入多个数字，空格分隔）：")
	fmt.Println("  0  全选")
	for _, k := range []string{"1", "2", "3", "4"} {
		fmt.Printf("  %s  %s\n", k, platforms[k].Name)
	}
	for {
		raw := input("\n输入选择: ")
		if raw == "" {
			continue
		}
		tokens := strings.Fields(raw)
		for _, t := range tokens {
			if t == "0" {
				return []string{"1", "2", "3", "4"}
			}
		}
		var valid []string
		for _, t := range tokens {
			if _, ok := platforms[t]; ok {
				valid = append(valid, t)
			}
		}
		if len(valid) > 0 {
			return valid
		}
		fmt.Println("  输入无效，请重新输入（0/1/2/3/4）")
	}
}

// ── 主流程 ────────────────────────────────────────────────

func main() {
	fmt.Println(strings.Repeat("=", 55))
	fmt.Println("  Chromium 夜间构建下载链接查询工具")
	fmt.Println(strings.Repeat("=", 55))

	major := selectMajor()
	keys := selectPlatforms()

	// 同时查询当前版本和上一版本的 Branch Position，用于 Linux 范围过滤
	fmt.Printf("\n查询 M%d 和 M%d 的 Branch Position...\n", major, major-1)
	branchPos, err := getBranchPos(major)
	if err != nil {
		fmt.Printf("错误: %v\n", err)
		return
	}
	branchPosPrev, err := getBranchPos(major - 1)
	if err != nil {
		fmt.Printf("错误: %v\n", err)
		return
	}
	fmt.Printf("M%d Branch Position: %d\n", major, branchPos)
	fmt.Printf("M%d Branch Position: %d\n\n", major-1, branchPosPrev)

	// 逐平台查询
	results := make(map[string]*BuildResult)
	for _, key := range keys {
		p := platforms[key]
		fmt.Printf("── %s\n", p.Name)
		result, err := findChromiumBuild(major, p, branchPos, branchPosPrev)
		if err != nil {
			fmt.Printf("    错误: %v\n", err)
		}
		results[key] = result
		fmt.Println()
	}

	// 汇总输出所有平台结果
	fmt.Println(strings.Repeat("=", 55))
	fmt.Printf("  查询结果汇总 ── Chromium M%d\n", major)
	fmt.Println(strings.Repeat("=", 55))
	for _, key := range keys {
		p := platforms[key]
		result := results[key]
		fmt.Printf("\n%s\n", p.Name)
		if result != nil {
			fmt.Printf("  版本号  : %s\n", result.Version)
			fmt.Printf("  构建号  : %s\n", result.Folder)
			fmt.Printf("  下载链接: %s\n", result.URL)
		} else {
			fmt.Printf("  未找到匹配的构建版本\n")
		}
	}

	fmt.Println()
	input("按回车键退出...")
}

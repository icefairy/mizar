// Package assets 内嵌随二进制发布的默认插件与技能，首次运行时释放到用户目录。
//
// 设计原则：
//   - **增量同步，保护用户改动**：目标任务不存在 → 写入；存在但与
//     「上次释放的内容」完全一致（即用户没动过）→ 覆盖为最新内置版本，
//     这样修复类更新（如跨平台 bug 修复）能真正送达老用户；用户改过的文件
//     一律保留不动。
//   - **可强制**：Release(..., force=true) 覆盖全部内置文件（覆盖前备份 .bak）。
//   - **可关闭**：调用方可通过 CLI 开关（--no-assets）跳过释放。
//   - **只放通用资产**：不含密钥、不绑定特定主机/平台的插件与技能才可内嵌。
//
// 为什么需要「与上次释放内容一致才覆盖」：曾经是纯粹的「只补缺」，导致
// 内置插件修好之后老用户机器上永远是坏掉的旧副本（例如 skill_market.ts 在
// Windows 上仍报 exit status 1），必须手动删文件才生效。
package assets

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
)

//go:embed all:extensions all:skills
var FS embed.FS

// manifestName 记录「上次由本程序释放的每个文件内容哈希」的清单文件名。
// 放在释放目录根下（extDir / skillDir 各一份）。
const manifestName = ".assets-manifest.json"

// ReleaseResult 释放结果统计。
type ReleaseResult struct {
	Written []string // 新释放的文件（相对路径）
	Updated []string // 内容更新为我方新版本的文件（用户未改动过）
	Skipped []string // 已存在且被保留（用户改动过 / 无记录）的文件
	Errors  []error
}

// Release 把内嵌资产释放到 extDir / skillDir（force=false 时保护用户改动）。
func Release(extDir, skillDir string) ReleaseResult {
	return ReleaseWith(extDir, skillDir, false)
}

// ReleaseWith 同 Release，可指定 force 强制覆盖（覆盖前备份为 <name>.bak）。
func ReleaseWith(extDir, skillDir string, force bool) ReleaseResult {
	var res ReleaseResult
	releaseTree(&res, "extensions", extDir, force)
	releaseTree(&res, "skills", skillDir, force)
	return res
}

// manifest 是 path → sha256(hex) 的映射。
type manifest map[string]string

func loadManifest(dir string) manifest {
	m := manifest{}
	b, err := os.ReadFile(filepath.Join(dir, manifestName))
	if err != nil {
		return m
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return manifest{}
	}
	return m
}

func saveManifest(dir string, m manifest) {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return
	}
	_ = os.MkdirAll(dir, 0o755)
	_ = os.WriteFile(filepath.Join(dir, manifestName), append(b, '\n'), 0o644)
}

func sum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// releaseTree 释放 embed 里 sub 子树到 dst 目录。
func releaseTree(res *ReleaseResult, sub, dst string, force bool) {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		res.Errors = append(res.Errors, err)
		return
	}
	mf := loadManifest(dst)
	changed := false
	err := fs.WalkDir(FS, sub, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		rel, _ := filepath.Rel(sub, path)
		target := filepath.Join(dst, rel)
		data, readErr := FS.ReadFile(path)
		if readErr != nil {
			res.Errors = append(res.Errors, readErr)
			return nil
		}
		newSum := sum(data)

		if disk, statErr := os.ReadFile(target); statErr == nil {
			diskSum := sum(disk)
			if diskSum == newSum {
				// 内容已是最新
				if mf[rel] != newSum {
					mf[rel] = newSum
					changed = true
				}
				return nil
			}
			// 目标已存在且内容与内置版不同。
			// 判断能否覆盖：
			//   force             → 覆盖（备份 .bak）
			//   有记录且一致       → 用户没动过，覆盖（内置修复能送达）
			//   无记录            → 老版本释放的文件（引入清单前），按「内置副本」
			//                       处理并覆盖，但一定先备份，用户改动不会丢
			//   有记录但不一致     → 用户改过，保留不动
			prev, known := mf[rel]
			if !force && known && diskSum != prev {
				res.Skipped = append(res.Skipped, sub+"/"+rel)
				return nil
			}
			if _, e := os.Stat(target + ".bak"); e != nil {
				_ = os.WriteFile(target+".bak", disk, 0o644)
			}
			if wErr := os.WriteFile(target, data, 0o644); wErr != nil {
				res.Errors = append(res.Errors, wErr)
				return nil
			}
			res.Updated = append(res.Updated, sub+"/"+rel)
			mf[rel] = newSum
			changed = true
			return nil
		}

		// 目标不存在 → 写入
		if mkErr := os.MkdirAll(filepath.Dir(target), 0o755); mkErr != nil {
			res.Errors = append(res.Errors, mkErr)
			return nil
		}
		if wErr := os.WriteFile(target, data, 0o644); wErr != nil {
			res.Errors = append(res.Errors, wErr)
			return nil
		}
		res.Written = append(res.Written, sub+"/"+rel)
		mf[rel] = newSum
		changed = true
		return nil
	})
	if err != nil {
		res.Errors = append(res.Errors, err)
	}
	if changed {
		saveManifest(dst, mf)
	}
}

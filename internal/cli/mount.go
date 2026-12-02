package cli

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"bdpan/internal/webdavsrv"
)

// parseMounts 解析 --mounts 值:逗号分隔的后端名,去重去空、统一小写。
// "all" → 当前已实现且可构造的后端集合(现阶段仅 baidu)。
func parseMounts(s string) ([]string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	if strings.EqualFold(s, "all") {
		return []string{"baidu"}, nil
	}
	seen := map[string]bool{}
	var out []string
	for _, p := range strings.Split(s, ",") {
		name := strings.ToLower(strings.TrimSpace(p))
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("--mounts 为空")
	}
	sort.Strings(out)
	return out, nil
}

// buildMount 按后端名构造一个挂在虚拟根下的 *DavFS,返回其停止函数(看门狗/凭据刷新)。
// 这是"组合根":唯一允许知道具体后端(百度/夸克…)存在的地方;
// RouterFS 与通用层保持 provider 无关。未实现的后端给出明确的分期提示。
func buildMount(name string, ttl time.Duration, tmpDir string, uploadThreads int) (*webdavsrv.DavFS, []func(), error) {
	switch name {
	case "baidu":
		c, err := client()
		if err != nil {
			return nil, nil, err
		}
		baidu := webdavsrv.NewBaiduBackend(c)
		baidu.SetUploadThreads(uploadThreads)
		dav, err := webdavsrv.NewDavFS(baidu, "/", ttl, tmpDir)
		if err != nil {
			return nil, nil, err
		}
		stops := []func(){dav.StartWatchdog(), startCredentialRefresher(c)}
		return dav, stops, nil
	case "quark":
		return nil, nil, fmt.Errorf("后端 %q 尚未实现(计划 P4)", name)
	case "lanzou":
		return nil, nil, fmt.Errorf("后端 %q 尚未实现(计划 P5)", name)
	case "github":
		return nil, nil, fmt.Errorf("后端 %q 尚未实现(计划 P2)", name)
	case "gitee":
		return nil, nil, fmt.Errorf("后端 %q 尚未实现(计划 P1)", name)
	case "onedrive":
		return nil, nil, fmt.Errorf("后端 %q 尚未实现(计划 P3)", name)
	case "huawei":
		return nil, nil, fmt.Errorf("后端 %q 尚未实现(计划 P6)", name)
	default:
		return nil, nil, fmt.Errorf("未知后端 %q(可用: baidu)", name)
	}
}

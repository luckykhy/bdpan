package panapi

import (
	"errors"
	"net/url"
	"strconv"
)

// UserInfo 是账号信息。
type UserInfo struct {
	BaiduName   string `json:"baidu_name"`
	NetdiskName string `json:"netdisk_name"`
	Uk          int64  `json:"uk"`
	VipType     int    `json:"vip_type"`
}

// UserInfo 获取当前登录账号信息,同时用于校验凭据有效性。
func (c *Client) UserInfo() (*UserInfo, error) {
	u := "https://pan.baidu.com/rest/2.0/xpan/nas?method=uinfo"
	if c.InOAuth() {
		u = c.addTokenParam(u)
	}
	var out struct {
		envelope
		UserInfo
	}
	if err := c.callJSON(httpGET, u, nil, &out); err != nil {
		return nil, err
	}
	info := out.UserInfo
	return &info, nil
}

// Quota 是容量信息(字节)。
type Quota struct {
	Total int64 `json:"total"`
	Used  int64 `json:"used"`
}

// Quota 获取网盘容量(仅 Cookie 模式支持;OAuth 沙箱模式无此接口)。
func (c *Client) Quota() (*Quota, error) {
	if c.InOAuth() && c.BDUSS == "" {
		return nil, errors.New("OAuth 沙箱模式不支持查询容量,请同时登录 Cookie 或略过")
	}
	u := "https://pan.baidu.com/api/quota?checkfree=1&checkexpire=1"
	var out struct {
		envelope
		Quota
	}
	if err := c.callJSON(httpGET, u, nil, &out); err != nil {
		return nil, err
	}
	q := out.Quota
	return &q, nil
}

// 简写,避免各文件重复 import net/http。
const (
	httpGET  = "GET"
	httpPOST = "POST"
)

// 供 fsops/upload 复用的表单构造。
func form(kv ...string) url.Values {
	v := url.Values{}
	for i := 0; i+1 < len(kv); i += 2 {
		v.Set(kv[i], kv[i+1])
	}
	return v
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

package httpapi_test

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

// 往返：PUT 存进去的 YAML 原文，GET 能逐字节原样拿回来。
func TestSystemConfigRoundTrip(t *testing.T) {
	h, token, _ := newAdminEnv(t)

	const yamlText = "http:\n  addr: \":8080\" # 监听\naccount_api:\n  avatar_max_mb: 1\n"
	rec := do(t, h, token, http.MethodPut, "/admin/api/system-config", `{"value":`+jsonString(yamlText)+`}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT status = %d, body = %s", rec.Code, rec.Body.String())
	}

	rec = do(t, h, token, http.MethodGet, "/admin/api/system-config", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var got struct {
		Seq   int64  `json:"seq"`
		Value string `json:"value"`
	}
	decode(t, rec, &got)
	if got.Value != yamlText {
		t.Fatalf("value = %q，期望逐字节等于 %q", got.Value, yamlText)
	}
}

func TestSystemConfigSaveRejectsInvalidYAML(t *testing.T) {
	h, token, _ := newAdminEnv(t)
	url := "/admin/api/system-config"

	rec := do(t, h, token, http.MethodPut, url, `{"value":`+jsonString(okConfig(1))+`}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("合法配置应当能存，status = %d, body = %s", rec.Code, rec.Body.String())
	}
	// 存进去下次启动就会读：顶层不是映射、拼错的键、缺必填项都在保存时拒掉。
	for name, v := range map[string]string{
		"顶层不是映射": "- a\n- b\n",
		"未知键":    "n: 3\naccount_api:\n  avatar_max_mb: 1\n",
		"缺头像上限":  "http:\n  addr: \":8080\"\n",
		"头像上限写错": "account_api:\n  avatar_max_mb: 0\n",
	} {
		rec = do(t, h, token, http.MethodPut, url, `{"value":`+jsonString(v)+`}`)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s 应当被拒，status = %d, body = %s", name, rec.Code, rec.Body.String())
		}
	}
}

// okConfig 是一份能启动的系统配置，n 让每份内容不同。
func okConfig(n int) string {
	return "account_api:\n  avatar_max_mb: " + strconv.Itoa(n) + "\n"
}

// 回滚到一份不能启动的老版本(缺必填项)要拒掉。
func TestSystemConfigRollbackRejectsUnbootable(t *testing.T) {
	h, token, deps := newAdminEnv(t)
	// 老库里的版本是绕过保存校验写进去的(本次改动之前存的)。
	bad, err := deps.SystemConfigs.Save(context.Background(), "http:\n  addr: \":8080\"\n")
	if err != nil {
		t.Fatal(err)
	}
	url := "/admin/api/system-config"
	if rec := do(t, h, token, http.MethodPut, url, `{"value":`+jsonString(okConfig(2))+`}`); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	rec := do(t, h, token, http.MethodPost, url+"/rollback", `{"seq":`+strconv.FormatInt(bad, 10)+`}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "avatar_max_mb") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

// PUT 是全量替换：第二次省略掉的 key 必须从当前值里消失。
func TestSystemConfigPutIsFullReplacement(t *testing.T) {
	h, token, _ := newAdminEnv(t)
	url := "/admin/api/system-config"

	do(t, h, token, http.MethodPut, url, `{"value":`+jsonString(okConfig(1)+"http:\n  addr: \":8080\"\n")+`}`)
	do(t, h, token, http.MethodPut, url, `{"value":`+jsonString(okConfig(1))+`}`)

	rec := do(t, h, token, http.MethodGet, url, "")
	var cur struct {
		Value string `json:"value"`
	}
	decode(t, rec, &cur)
	if strings.Contains(cur.Value, "http:") {
		t.Fatalf("http 应当从当前值消失，value = %q", cur.Value)
	}
}

func TestSystemConfigVersionsAndRollback(t *testing.T) {
	h, token, _ := newAdminEnv(t)
	url := "/admin/api/system-config"

	for _, v := range []int{1, 2} {
		rec := do(t, h, token, http.MethodPut, url, `{"value":`+jsonString(okConfig(v))+`}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("保存 %d status = %d, body = %s", v, rec.Code, rec.Body.String())
		}
	}

	rec := do(t, h, token, http.MethodGet, url+"/versions", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("版本列表 status = %d", rec.Code)
	}
	var versions []struct {
		Seq       int64 `json:"seq"`
		CreatedAt int64 `json:"createdAt"`
	}
	decode(t, rec, &versions)
	if len(versions) != 2 {
		t.Fatalf("版本数 = %d，期望 2", len(versions))
	}
	if versions[0].Seq != 2 {
		t.Fatalf("第一条 seq = %d，期望 2（降序）", versions[0].Seq)
	}

	rec = do(t, h, token, http.MethodPost, url+"/rollback", `{"seq":1}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("回滚 status = %d, body = %s", rec.Code, rec.Body.String())
	}

	rec = do(t, h, token, http.MethodGet, url, "")
	var cur struct {
		Seq   int64  `json:"seq"`
		Value string `json:"value"`
	}
	decode(t, rec, &cur)
	if cur.Seq != 3 {
		t.Fatalf("回滚后 seq = %d，期望 3", cur.Seq)
	}
	if cur.Value != okConfig(1) {
		t.Fatalf("回滚后 value = %q，期望 %q", cur.Value, okConfig(1))
	}
}

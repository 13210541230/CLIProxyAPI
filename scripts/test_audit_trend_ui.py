"""Check the embedded audit chart with deterministic, offline data."""
from pathlib import Path
from playwright.sync_api import sync_playwright

source = Path(__file__).resolve().parents[1] / "plugins/enterprise-access-audit/go/internal/management/ui/index.html"
html = source.read_text(encoding="utf-8").replace("const callHost =", "const unusedHost =")
html = html.replace("      load();\n    })();", """
      window.calls=[];
      const callHost = async (method,path) => {
        if(!path.includes('/audit?')) return {};
        window.calls.push(path);
        const params=new URLSearchParams(path.split('?')[1]);
        const from=Number(params.get('trend_from')), to=Number(params.get('trend_to'));
        const step=60, n=Math.ceil((to-from)/step);
        const data=scale=>({counts:[1,2,3].map(k=>k===3 && window.missing?null:
          Array.from({length:n},(_,j)=>Math.round(scale*(18+11*Math.sin(j*.24+k)+3*Math.cos(j*1.5))))),
          concurrent:[1,2,3].map(k=>k===3 && window.missing?null:Array.from({length:n},(_,j)=>scale*(j%3))),
          timed:[1,2,3].map(()=>Array.from({length:n},(_,j)=>j===1?0:2)),
          duration_ms:[1,2,3].map(()=>Array.from({length:n},(_,j)=>j===1?0:500+100*(j%6))),
          active:scale*4,estimated:[0,0,3]});
        return {pagination:{total:32435,page:1,page_size:25},trend:{today:18715,from,to,step,all:data(3),names:{a:'研发池',b:'产品池'},pools:{a:data(2),b:data(1)}}};
      };
      state.loading=false;
      trendView.date='2026-01-08';
      refreshAudit(1);
    })();""")

with sync_playwright() as pw:
    browser = pw.chromium.launch()
    page = browser.new_page(viewport={"width": 1200, "height": 940})
    errors = []
    page.on("pageerror", lambda error: errors.append(str(error)))
    page.route("**/*", lambda route: route.abort())
    page.set_default_timeout(3000)
    page.set_content(html)
    el = page.locator
    assert not errors, errors
    assert el("[data-metric=concurrency] path").count() == 3
    assert el(".audit-totals .value").all_inner_texts()[:2] == ["32435", "18715"]
    assert el(".trend-plot").count() == 2
    assert el("[data-metric=latency]").get_attribute("aria-valuemax") == "1439"
    assert el("[data-metric=latency] path").count() == 3
    el("[data-metric=concurrency]").focus()
    assert "0 并发" in el("[data-metric=concurrency] .trend-tip").inner_text()
    assert "采样并发峰值 6" in el(".trend").inner_text()
    assert "250 ms" in el("[data-metric=latency] .trend-tip").inner_text()
    el("[data-metric=concurrency]").press("ArrowRight")
    assert "3 并发" in el("[data-metric=concurrency] .trend-tip").inner_text()
    assert "无样本" in el("[data-metric=latency] .trend-tip").inner_text()
    el("[data-trend-pool]").select_option("p:a")
    assert "采样并发峰值 4" in el(".trend").inner_text()
    assert "活跃 Key 8" in el(".trend").inner_text()
    el("[data-trend-rank] summary").click()
    el('[data-trend-id="b"]').click()
    assert el("[data-trend-pool]").input_value() == "p:b"
    assert page.evaluate("calls.length") == 1
    assert "较上周同日" in el("[data-trend-rank]").inner_text()
    el("[data-metric=concurrency]").hover()
    assert "上周同日" in el("[data-metric=concurrency] .trend-tip").inner_text()
    before = int(el("[data-metric=concurrency]").get_attribute("aria-valuenow"))
    el("[data-metric=concurrency]").press("ArrowRight")
    assert int(el("[data-metric=concurrency]").get_attribute("aria-valuenow")) == before + 1
    page.evaluate("window.missing=true")
    el('[name="start"]').fill("09:00")
    el('[name="end"]').fill("10:00")
    el(".trend-controls button.primary").click()
    assert "无记录" in el(".trend-key").inner_text()
    assert el("[data-metric=latency]").get_attribute("aria-valuemax") == "59"
    assert "每 1 分钟" in el(".trend").inner_text()
    assert el("[data-metric=concurrency] path").count() == 2
    el('[data-trend-line="1"]').click()
    assert el("[data-metric=concurrency] path").count() == 1
    el('[name="end"]').fill("08:00")
    el(".trend-controls button.primary").click()
    assert page.evaluate("calls.length") == 2
    page.set_viewport_size({"width": 390, "height": 840})
    assert el(".trend").evaluate("e=>e.scrollWidth<=e.clientWidth+1")
    assert not errors, errors
    browser.close()
print("PASS: pool selection, time range, comparisons, missing data, keyboard and narrow layout")

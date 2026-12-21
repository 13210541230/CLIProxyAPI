"""Exercise the embedded account editor with synthetic data and no network."""
from pathlib import Path
from playwright.sync_api import sync_playwright

source = Path(__file__).resolve().parents[1] / "plugins/enterprise-access-audit/go/internal/management/ui/index.html"
html = source.read_text(encoding="utf-8").replace("const callHost =", "const unusedHost =")
html = html.replace("      load();\n    })();", """
      const files = ['alice','bob','carol','dan','erin'].map(id =>
        ({id, email:id+'@example.org', provider:'codex', disabled:id==='dan'}));
      window.policy = {version:1, pools:[{id:'a',name:'研发部',enabled:true},{id:'b',name:'产品部',enabled:true}],
        members:[{poolId:'a',authId:'alice',enabled:true,priority:5},
                 {poolId:'a',authId:'removed-file',enabled:true,priority:7},
                 {poolId:'b',authId:'bob',enabled:true,priority:1}],
        bindings:[{apiKeyHash:'12345678',poolId:'a',crossPoolExempt:true}]};
      const callHost = async (method,path,body) => {
        if (path.endsWith('/paused')) return {entries:[{key_hash:'ffffffff'}]};
        if (path.endsWith('/metadata')) return {items:['12345678','bbbbbbbb','cccccccc','dddddddd','eeeeeeee','ffffffff'].map((key,i)=>({
          apiKeyHash:key.padEnd(64,'0'),userName:'Person'+i,departmentId:i===4?'':String(i%2+1),email:'p'+i+'@example.org'
        }))};
        if (method === 'PUT') {
          if (window.fail) throw new Error('save failed');
          window.policy = body.policy;
        }
        if (path === AP) return {policy:window.policy};
        if (path.endsWith('/auth-files')) return {files};
        return {};
      };
      state.tab='account-pools';
      state.loading=false;
      loadKeyMetadata().then(apLoad);
    })();""")

with sync_playwright() as browser_api:
    browser = browser_api.chromium.launch()
    page = browser.new_page(viewport={"width": 1180, "height": 940})
    page.set_default_timeout(3000)
    errors = []
    page.on("pageerror", lambda error: errors.append(str(error)))
    page.route("**/*", lambda route: route.abort())
    page.set_content(html)
    el = page.locator
    assert not errors, errors
    assert "2" in el("[data-free-members]").inner_text()
    el("[data-free-members]").click()
    assert el("[data-ap-member]").count() == 2
    el("[data-member-search]").fill("car")
    el("[data-member-bulk]").click()
    el("[data-member-search]").fill("")
    assert el("[data-ap-member]:checked").count() == 1
    el("[data-member-bulk]").click()
    assert el("[data-ap-member]:checked").count() == 2
    el("[data-member-reset]").click()
    assert el("[data-ap-member]:checked").count() == 0
    el("[data-member-bulk]").click()
    el('[data-action="ap-reload"]').click()
    assert "2" in el('[data-member-pending="a"]').inner_text()
    el('[data-ap-select="b"]').click()
    assert el("[data-ap-member]:checked").count() == 0
    el('[data-ap-select="a"]').click()
    assert el("[data-ap-member]:checked").count() == 2
    el('[data-filter="other"]').click()
    assert "产品部" in el(".member-list").inner_text()
    el('[data-filter="edits"]').click()
    assert el("[data-ap-member]").count() == 2
    page.evaluate("window.fail=true")
    save = el('[data-action="ap-save-members"]')
    save.click()
    assert save.is_enabled() and el("[data-ap-member]:checked").count() == 2
    page.evaluate("window.fail=false")
    save.click()
    assert save.is_disabled()
    saved = page.evaluate("window.policy")
    assert [m["authId"] for m in saved["members"]] == ["alice","removed-file","bob","carol","erin"]
    assert saved["members"][0]["priority"] == 5 and saved["bindings"][0]["crossPoolExempt"]
    el('[data-filter="current"]').click()
    assert el("[data-ap-member]:checked").count() == 3
    el('[data-ap-member][value="alice"]').uncheck()
    page.once("dialog", lambda dialog: dialog.dismiss())
    save.click()
    assert page.evaluate("window.policy.version") == 2
    page.once("dialog", lambda dialog: dialog.accept())
    save.click()
    assert page.evaluate("window.policy.members.map(m=>m.authId)") == ["removed-file","bob","carol","erin"]
    page.set_viewport_size({"width": 390, "height": 850})
    assert el("#member-editor").evaluate("e=>e.scrollWidth<=e.clientWidth+1")
    assert not errors, errors
    page.evaluate("window.policy.bindings.push({apiKeyHash:'b'.repeat(8).padEnd(64,'0'),poolId:'b',crossPoolExempt:true})")
    el('[data-action="ap-reload"]').click()
    assert '3' in el('[data-free-users]').inner_text()
    el('[data-free-users]').click()
    assert el('[data-ap-user]').count() == 3
    assert el('[data-action="ap-clear-dept"]').is_disabled()
    assert el('#user-editor').evaluate("e=>e.scrollWidth<=e.clientWidth+1")
    bulk = el('[data-action="ap-select-all-users"]')
    bulk.click()
    el('[data-ap-user-query]').fill('p4@')
    assert el('[data-ap-user]:checked').count() == 1
    el('[data-ap-select="b"]').click()
    assert el('[data-ap-user]:checked').count() == 0
    el('[data-ap-dept]').select_option('1')
    assert el('[data-ap-user]').count() == 1
    bulk.click()
    bind = el('[data-action="ap-bind"]')
    page.evaluate('window.fail=true')
    bind.click()
    assert el('[data-ap-user]:checked').count() == 1 and bind.is_enabled()
    page.evaluate('window.fail=false')
    before = page.evaluate('window.policy.bindings')
    bind.click()
    after = page.evaluate('window.policy.bindings')
    assert after[:-1] == before and after[-1] == dict(apiKeyHash='c'*8+'0'*56,poolId='b')
    assert el('[data-ap-user]').count() == 0 and '2' in el('[data-free-users]').inner_text()
    el('[data-free-users]').click()
    el('[data-user-filter="other"]').click()
    bulk.click()
    page.once('dialog', lambda dialog: dialog.dismiss())
    bind.click()
    assert page.evaluate('window.policy.bindings') == after
    assert not errors, errors
    page.evaluate("window.policy.bindings.push({apiKeyHash:'99999999',poolId:'a'})")
    el('[data-action="ap-reload"]').click()
    el('[data-ap-select="a"]').click()
    el('[data-user-filter="paused"]').click()
    assert el('[data-ap-user]').count() == 1 and el('[data-ap-user]').is_disabled()
    for kind in ('user','member'):
        section = el('[data-missing="'+kind+'"]')
        section.locator('summary').click()
        page.once('dialog', lambda dialog: dialog.accept())
        section.locator('button').click()
        assert section.count() == 0
    assert page.evaluate('window.policy.bindings') == after
    assert page.evaluate('window.policy.members.map(m=>m.authId)') == ['bob','carol','erin']
    assert not errors, errors
    browser.close()
print("PASS: filtered selection, draft isolation, retry, preservation, removal and narrow layout")

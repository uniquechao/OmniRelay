import assert from 'node:assert/strict';
import {createRequire} from 'node:module';
import {join} from 'node:path';
import {test} from 'node:test';

const require=createRequire(import.meta.url);
const origin=process.env.OMNIRELAY_BROWSER_ORIGIN;
const today=new Intl.DateTimeFormat('en-CA',{timeZone:'Asia/Shanghai',year:'numeric',month:'2-digit',day:'2-digit'}).format(new Date());
const businessDate=new Date(today+'T00:00:00Z');
if ([0,6].includes(businessDate.getUTCDay())) businessDate.setUTCDate(businessDate.getUTCDate()-(businessDate.getUTCDay()===0?2:1));
const day=businessDate.toISOString().slice(0,10);
const api='/api/v1/timesheets';

test('工时日报正式网页和飞书 H5 经同一服务完成跨角色填报和审核', {skip:!origin}, async t=>{
  const {chromium}=require(process.env.OMNIRELAY_PLAYWRIGHT_MODULE || 'playwright-core');
  const browser=await chromium.launch({executablePath:process.env.OMNIRELAY_CHROME,args:['--ignore-certificate-errors']});
  t.after(()=>browser.close());
  const errors=[];
  const evidence=process.env.OMNIRELAY_BROWSER_SCREENSHOTS;
  const capture=(page,name)=>evidence && page.screenshot({path:join(evidence,'timesheets-'+name+'.png')});
  async function login(username,route,viewport,expected=route){
    const context=await browser.newContext({ignoreHTTPSErrors:true,viewport});
    const page=await context.newPage();
    page.setDefaultTimeout(8000);
    page.on('pageerror',err=>errors.push(err.message));
    await page.goto(origin+'/#/'+route);
    await page.locator('#login-username').fill(username);
    await page.locator('#login-password').fill('fixture-password-only');
    await page.locator('#password-login button[type=submit]').click();
    await page.waitForURL(url=>url.hash==='#/'+expected);
    return page;
  }
  async function route(page,path,heading) {
    await page.goto(origin+'/#/'+path);
    await page.getByRole('heading',{name:heading,exact:true}).first().waitFor();
  }
  async function apiStatus(page,path,status) {
    const response=await page.request.get(origin+api+path);
    assert.equal(response.status(),status,await response.text());
    return response.json();
  }
  async function write(page,path,method,expected) {
    const response=page.waitForResponse(r=>new URL(r.url()).pathname===api+path && r.request().method()===method);
    await expected.click();
    const result=await response;
    assert.equal(result.status(),200,await result.text());
    return result.json();
  }
  async function selectProject(section,keyword,name) {
    const search=section.getByRole('combobox',{name:'项目'});
    await search.click();
    assert.equal(await section.getByRole('option').count(),0);
    await search.fill(keyword);
    await section.getByRole('option',{name:new RegExp(name)}).click();
    assert.ok(await section.getByRole('button',{name:'清除项目 '+name}).isVisible());
  }
  const desktop={width:1440,height:900};
  const admin=await login('admin','timesheets/scope',desktop);
  const scope=admin.locator('#timesheet-scope');
  await scope.getByRole('checkbox',{name:'全选研发部及下属成员'}).check();
  await scope.getByRole('navigation',{name:'部门目录'}).getByRole('button',{name:/研发部/}).click();
  await scope.getByRole('checkbox',{name:'operator',exact:true}).uncheck();
  await scope.getByRole('navigation',{name:'部门目录'}).getByRole('button',{name:'平台组',exact:true}).click();
  assert.ok(await scope.getByRole('checkbox',{name:'historical',exact:true}).isChecked());
  await scope.getByRole('searchbox').fill('historical');
  await scope.getByRole('checkbox',{name:'historical',exact:true}).check();
  await write(admin,'/scope','PUT',scope.getByRole('button',{name:'保存范围'}));
  await scope.getByRole('searchbox').clear();
  await capture(admin,'scope-desktop');

  const member=await login('historical','timesheets?day='+day,desktop);
  const report=member.locator('.ts-report');
  await report.getByRole('combobox',{name:'项目'}).waitFor();
  assert.equal(await member.locator('[data-nav=timesheet-review]:visible').count(),0);
  await apiStatus(member,'/review/projects',403);
  await apiStatus(member,'/scope',403);
  const first=report.getByRole('region',{name:'项目明细 1'});
  const second=report.getByRole('region',{name:'项目明细 2'});
  await selectProject(first,'北辰','北辰交付项目');
  await first.getByRole('button',{name:'4h'}).click();
  await first.getByRole('textbox',{name:'今日成果'}).fill('**完成第一项**');
  await first.getByRole('textbox',{name:'明天计划'}).fill('复核验收');
  await report.getByRole('button',{name:'添加项目'}).click();
  const choices=await apiStatus(member,'/report?day='+day,200);
  const other=choices.projects.find(project=>project.id==='other-project');
  assert.equal(choices.projects.some(project=>project.id==='closed-project'),false);
  await selectProject(second,other.code,'云帆运营试点');
  await second.getByRole('button',{name:'5h'}).click();
  await report.getByRole('button',{name:'提交日报'}).click();
  await report.getByRole('alert').filter({hasText:'8 小时'}).waitFor();
  await second.getByRole('button',{name:'4h'}).click();
  await second.getByRole('textbox',{name:'今日成果'}).fill('完成第二项');
  await second.getByRole('textbox',{name:'明天计划'}).fill('联系用户');
  await write(member,'/draft','POST',report.getByRole('button',{name:'保存草稿'}));
  await capture(member,'web-desktop');
  await member.setViewportSize({width:390,height:844});
  await route(member,'timesheets/h5?day='+day,'工作日报');
  assert.equal(await member.getByRole('textbox',{name:'今日成果'}).first().inputValue(),'**完成第一项**');
  for(const label of ['前天','昨天','今天'])assert.ok(await member.getByRole('button',{name:label,exact:true}).isVisible());
  assert.equal(await member.locator('#action-expand').count(),1);
  assert.ok(await member.evaluate(()=>document.documentElement.scrollWidth<=innerWidth+1));
  await capture(member,'h5-mobile');
  const submitted=await write(member,'/submit','POST',member.getByRole('button',{name:'提交日报'}));
  assert.equal(submitted.channel,'飞书 H5');
  assert.equal(submitted.entries.length,2);
  const projectReport=await member.request.get(origin+'/api/v1/projects/acceptance-project/reports?date_from='+day+'&date_to='+day);
  assert.equal(projectReport.status(),200,await projectReport.text());
  assert.deepEqual((await projectReport.json()).data.items.map(item=>item.note),['**完成第一项**']);

  const projectDetails='projects/acceptance-project/reports?day='+day;
  await route(member,projectDetails,'日报明细');
  const memberDetails=member.getByRole('table',{name:'日报明细'});
  await memberDetails.getByText('完成第一项',{exact:true}).waitFor();
  assert.equal(await memberDetails.getByRole('button',{name:'批注',exact:true}).count(),0);
  assert.equal(await memberDetails.getByRole('checkbox').count(),0);
  await member.setViewportSize({width:390,height:844});
  assert.ok(await member.evaluate(()=>document.documentElement.scrollWidth<=innerWidth+1));
  await capture(member,'project-details-mobile');
  await member.setViewportSize(desktop);
  await member.getByRole('link',{name:'项目简报',exact:true}).click();
  await member.getByRole('heading',{name:'项目简报',exact:true}).waitFor();

  const manager=await login('project_operator','timesheets/review?day='+day,desktop);
  const list=manager.locator('#timesheet-review');
  await list.getByRole('button',{name:/北辰交付项目/}).waitFor();
  assert.equal(await list.getByRole('button',{name:'云帆运营试点'}).count(),0);
  await apiStatus(manager,'/review/totals?project=other-project&start='+day+'&end='+day,403);
  await manager.emulateMedia({reducedMotion:'reduce'});
  await manager.getByRole('button',{name:'切换深色主题'}).filter({visible:true}).click();
  assert.equal(await manager.locator('html').getAttribute('data-theme'),'dark');
  const globalDetails=list.getByRole('table',{name:'工时审阅明细'});
  await globalDetails.getByText('完成第一项',{exact:true}).waitFor();
  const reviewColumns=await globalDetails.getByRole('columnheader').allTextContents();
  await capture(manager,'review-desktop-dark');
  await route(manager,projectDetails,'日报明细');
  const details=manager.getByRole('table',{name:'日报明细'});
  await details.getByText('完成第一项',{exact:true}).waitFor();
  assert.deepEqual(await details.getByRole('columnheader').allTextContents(),reviewColumns);
  await manager.getByRole('button',{name:'按周',exact:true}).click();
  await details.getByText('完成第一项',{exact:true}).waitFor();
  await capture(manager,'project-details-desktop-dark');
  await details.getByRole('button',{name:'批注',exact:true}).click();
  const dialog=manager.getByRole('dialog',{name:'日报批注'});
  await dialog.locator('strong').filter({hasText:'完成第一项'}).waitFor();
  await dialog.getByRole('textbox',{name:'批注意见'}).fill('列出验收细项');
  await dialog.getByRole('button',{name:'拒绝',exact:true}).click();
  const reject=manager.getByRole('dialog',{name:'拒绝工时'});
  assert.equal(await reject.getByRole('textbox',{name:'拒绝原因'}).inputValue(),'列出验收细项');
  await write(manager,'/review/decision','POST',reject.getByRole('button',{name:'确认拒绝'}));

  await route(manager,'timesheets/review?day='+day,'工时审阅');
  await manager.getByRole('button',{name:'拒绝',exact:true}).first().click();
  await manager.getByRole('table',{name:'工时审阅明细'}).getByText('列出验收细项',{exact:true}).waitFor();

  await route(admin,'timesheets/review?day='+day+'&project=other-project','工时审阅');
  await write(admin,'/review/decision','POST',admin.getByRole('button',{name:'通过本日',exact:true}));
  await route(member,'timesheets?day='+day,'填写日报');
  await member.getByText('列出验收细项',{exact:true}).waitFor();
  await member.getByText('系统管理员',{exact:false}).first().waitFor();
  await member.getByRole('button',{name:'修改并重新提交'}).click();
  await member.getByRole('textbox',{name:'今日成果'}).fill('补充验收细项');
  await write(member,'/correct','POST',member.getByRole('button',{name:'重新提交',exact:true}));
  const corrected=await apiStatus(member,'/report?day='+day,200);
  assert.deepEqual(corrected.entries.map(entry=>entry.status),['pending','approved']);
  assert.equal(corrected.entries[0].events[0].role,'项目经理');
  assert.equal(corrected.entries[1].events[0].role,'系统管理员');
  assert.deepEqual(errors,[]);
});

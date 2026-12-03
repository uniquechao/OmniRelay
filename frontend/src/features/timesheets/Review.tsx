import {useEffect,useLayoutEffect,useRef,useState} from 'react';
import {keepPreviousData,useMutation,useQuery,useQueryClient} from '@tanstack/react-query';
import {Button,DateStrip,Loading,PageHeading,TextArea,TextField,notify} from '../../ui/components/Elements';
import {Dialog} from '../../ui/components/Widgets';
import {Markdown} from '../../ui/components/Content';
import {connectSplitPane} from '../chat/split-pane';
import {z} from '../../api/validation';
import {errorText,hours,initialDay,projectSchema,reviewPageSchema,statuses,timesheet,totalsSchema,weekRange,type ReviewRow} from './api';
import {Events,ReportStatus} from './Reports';

const filters={all:'全部',pending:'未审核',approved:'已审核',rejected:'拒绝'};
const result=z.object({count:z.number()});
const personTime=(units:number,divisor:number)=>{
  const value=units/(100*divisor);
  return value>0 && value<0.001 ? '<0.001' : value.toLocaleString('zh-CN',{maximumFractionDigits:3});
};
const reviewActions=[{value:'approve',label:'通过',tone:'success'},{value:'reject',label:'拒绝',tone:'danger'}] satisfies {value:string;label:string;tone:'success'|'danger'}[];
type Target={id:string;version:number};
type Decision={action:'approved'|'rejected'|'comment';targets:Target[];text:string;period?:boolean};
export function ReviewPage({hash}:{hash:string}) {
  const [project,setProject]=useState(new URLSearchParams(hash.split('?')[1]).get('project') ?? '');
  const query=useQuery({queryKey:['timesheet','review-projects'],queryFn:({signal})=>timesheet('/review/projects',z.array(projectSchema),{signal})});
  const root=useRef<HTMLElement>(null);
  const ready=Boolean(query.data?.length);
  useLayoutEffect(()=>{
    if(!root.current || !ready)return;
    const controller=new AbortController();
    connectSplitPane(root.current,{storageKey:'omni-relay.timesheets.review-width',defaultRatio:.195,minDirectory:190,signal:controller.signal});
    return ()=>controller.abort();
  },[ready]);
  const list=query.data ?? [];
  const active=list.find(item=>item.id===project) ?? list[0];
  return <section className="ts-page"><PageHeading title="工时审阅"/>
    {query.isPending?<Loading/>:query.isError?<p role="alert">{errorText(query.error)} <Button onClick={()=>void query.refetch()}>重试</Button></p>:
      active?<section id="timesheet-review" ref={root} className="sheet ts-review">
      <aside id="ts-projects"><h2>审阅项目</h2><div className="ts-projects">{list.map(item=><Button key={item.id} aria-pressed={item.id===active.id} onClick={()=>setProject(item.id)}>
        {item.name}{item.pending && <span className="ts-dot" aria-label="有待审核工时"/>}
      </Button>)}</div></aside>
      <div className="split-handle ts-split" role="separator" aria-orientation="vertical" aria-label="调整审阅项目列表宽度" aria-controls="ts-projects" tabIndex={0}/>
      <ReviewDetail project={active.id} name={active.name} hash={hash}/>
    </section>:<p className="sheet" role="status">暂无可审阅的项目。</p>}
  </section>;
}
export function ReviewDetail({project,name,hash,projectView=false}:{
  project:string;name:string;hash:string;projectView?:boolean;
}) {
  const [day,setDay]=useState(()=>initialDay(hash));
  const [search,setSearch]=useState(()=>projectView?(new URLSearchParams(hash.split('?')[1]).get('q') ?? '').trim():'');
  const [keyword,setKeyword]=useState(search);
  const [mode,setMode]=useState<'day'|'week'>('day');
  const [filter,setFilter]=useState(projectView?'all':'pending');
  const [sort,setSort]=useState({key:'date',direction:'desc'});
  const [page,setPage]=useState(0);
  const [size,setSize]=useState(10);
  const [selection,setSelection]=useState<{scope:string;rows:Target[]}>({scope:'',rows:[]});
  const [overlay,setOverlay]=useState<{row?:ReviewRow;targets?:Target[]}>();
  const [rejectDraft,setRejectDraft]=useState('');
  const [comment,setComment]=useState('');
  const [failure,setFailure]=useState('');
  useEffect(()=>{
    setPage(0);setSelection({scope:'',rows:[]});setOverlay(undefined);setFailure('');
  },[project]);
  const cache=useQueryClient();
  const [start,end]=weekRange(day,mode);
  const range=new URLSearchParams({project,start,end});
  const rangeKey=range.toString();
  const selectionKey=JSON.stringify([rangeKey,filter,search]);
  const selected=selection.scope===selectionKey?selection.rows:[];
  const activePage=selection.scope===selectionKey?page:0;
  const entriesPath=projectView?'/project-entries':'/review/entries';
  const query=useQuery({
    placeholderData:projectView?keepPreviousData:undefined,
    queryKey:['timesheet','review',entriesPath,rangeKey,filter,search,sort,activePage,size],
    queryFn:({signal})=>timesheet(entriesPath+'?'+new URLSearchParams({...Object.fromEntries(range),status:filter,...(search?{q:search}:{}),sort:sort.key,dir:sort.direction,offset:String(activePage*size),limit:String(size)}),reviewPageSchema,{signal}),
  });
  const canReview=!search && (!projectView || query.data?.can_review===true);
  const totals=useQuery({enabled:canReview,queryKey:['timesheet','review-totals',rangeKey],queryFn:({signal})=>timesheet('/review/totals?'+range,totalsSchema,{signal})});
  const mutation=useMutation({
    mutationFn:(decision:Decision)=>timesheet('/review/decision',result,{method:'POST',body:{project,start,end,...decision}}),
    onSuccess:response=>{
      setOverlay(undefined);setSelection({scope:selectionKey,rows:[]});
      setPage(0);
      void cache.invalidateQueries({queryKey:['timesheet']});
      notify('success','已处理 '+response.count+' 条明细');
    },
    onError:error=>{setFailure(errorText(error));void cache.invalidateQueries({queryKey:['timesheet','review']});},
  });
  const pending=query.data?.items.filter(row=>row.reviewable && row.status==='pending') ?? [];
  const checked=new Set(selected.map(row=>row.id));
  const count=Math.max(1,Math.ceil((query.data?.total ?? 0)/size));
  const row=overlay?.row;
  const reject=Boolean(overlay?.targets);
  function updatePage(value:number) {setSelection({scope:selectionKey,rows:selected});setPage(value);}
  function chooseRows(rows:Target[],enabled:boolean) {
    const ids=new Set(rows.map(row=>row.id));
    setSelection({scope:selectionKey,rows:[...selected.filter(row=>!ids.has(row.id)),...(enabled?rows.map(({id,version})=>({id,version})):[])]});
  }
  function action(action:Decision['action'],targets:Target[],text='',period=false) {
    setFailure('');
    mutation.mutate({action,targets:targets.map(({id,version})=>({id,version})),text,period});
  }
  function openReject(targets:Target[],text='') {
    setFailure('');setRejectDraft(text);setOverlay({targets});
  }
  function searchReports(value:string) {
    const query = value.trim();
    const url = new URL(location.href);
    const [path, currentQuery] = url.hash.split('?');
    const params = new URLSearchParams(currentQuery);
    if (query) params.set('q', query);
    else params.delete('q');
    url.hash = path + (params.size ? '?' + params : '');
    history.replaceState(history.state, '', url);
    setSearch(query);
    setPage(0);
    setSelection({scope:'',rows:[]});
    setOverlay(undefined);
    setFailure('');
  }
  function changeSort(key:string) {setSort({key,direction:sort.key===key && sort.direction==='asc'?'desc':'asc'});updatePage(0);}
  return <div className="ts-review-detail"><header className="ts-review-summary"><h2>{name}</h2>
    {canReview && totals.data && <dl>{[
      ['累计人天',personTime(totals.data.approved,8),'人天'],['累计人月',personTime(totals.data.approved,176),'人月'],
      ['期间人天',personTime(totals.data.period_approved,8),'人天'],['期间未审核人时',hours(totals.data.period_pending),'小时'],
    ].map(([label,value,unit])=><div key={label}><dt>{label}</dt><dd><strong>{value}</strong> {unit}</dd></div>)}</dl>}
    {canReview && totals.isError && <p role="alert">{errorText(totals.error)}</p>}
    <small>{search?'跨日期搜索结果（只读）':start===end?start:start+' 至 '+end}{canReview && ' · 8 小时 = 1 人天 · 22 人天 = 1 人月'}</small>
    </header>
    <div className="ts-review-tools"><h3>{projectView?'日报明细':'审阅明细'}</h3>
      <div className="ts-inline" aria-label="审核状态" role="group">{Object.entries(filters).map(([id,label])=>
        <Button key={id} tone={id==='pending'?'warning':id==='approved'?'success':id==='rejected'?'danger':'neutral'} aria-pressed={id===filter} onClick={()=>{setFilter(id);setPage(0);setSelection({scope:'',rows:[]});}}>{label}</Button>)}</div>
      {!search && <><div className="ts-inline" role="group" aria-label="审阅周期">{(['day','week'] as const).map(value=><Button key={value}
        aria-pressed={mode===value} onClick={()=>{setMode(value);setPage(0);setSelection({scope:'',rows:[]});}}>{value==='day'?'按天':'按周'}</Button>)}</div>
      <DateStrip mode={mode} value={day} onChange={value=>{setDay(value);setPage(0);setSelection({scope:'',rows:[]});}}/></>}
      {canReview && <div className="ts-inline">
        {selected.length>0?<><span>已选 {selected.length} 条</span><Button onClick={()=>setSelection({scope:selectionKey,rows:[]})}>清除选择</Button></>:
          <Button tone="success" disabled={!totals.data?.period_pending || !['pending','all'].includes(filter) || mutation.isPending}
            onClick={()=>action('approved',[],'',true)}>通过本{mode==='day'?'日':'周'}</Button>}
        <Button tone="success" disabled={!selected.length || mutation.isPending} onClick={()=>action('approved',selected)}>批量通过</Button>
        <Button tone="danger" disabled={!selected.length || mutation.isPending} onClick={()=>openReject(selected)}>批量拒绝</Button>
      </div>}
      {projectView && <form className="ts-inline ts-report-search" role="search" aria-label="搜索项目日报" onSubmit={event=>{
        event.preventDefault();
        searchReports(keyword);
      }}>
        <TextField label="姓名或工作内容" type="search" maxLength={200} value={keyword} onChange={event=>setKeyword(event.target.value)}/>
        <Button type="submit">跨日期搜索</Button>
        {search && <Button type="button" onClick={()=>{setKeyword('');searchReports('');}}>清除搜索</Button>}
      </form>}
    </div>
    {!overlay && failure && <p role="alert" className="ts-reason">{failure}</p>}
    {query.isPending || query.isPlaceholderData?<Loading/>:query.isError?<p role="alert">{errorText(query.error)} <Button onClick={()=>void query.refetch()}>重试</Button></p>:
      <><div className="ts-table-scroll"><table className={canReview?undefined:'ts-read-only'} aria-label={projectView?'日报明细':'工时审阅明细'}><thead><tr>
        {canReview && <th><input type="checkbox" aria-label="选择本页待审明细" disabled={!pending.length} checked={pending.length>0 && pending.every(r=>checked.has(r.id))}
          onChange={e=>chooseRows(pending,e.target.checked)}/></th>}
        {([['member','姓名'],['date','日期']] as const).map(([id,label])=><th key={id} aria-sort={id===sort.key?(sort.direction==='asc'?'ascending':'descending'):'none'}>
          <Button onClick={()=>changeSort(id)}>{label} {id===sort.key?(sort.direction==='asc'?'↑':'↓'):'↕'}</Button></th>)}
        <th>工作内容</th><th>明天计划</th><th>工时</th><th>批注</th><th>{canReview?'操作':'审核状态'}</th></tr></thead><tbody>
        {query.data.items.map(item=><tr key={item.id}>
          {canReview && <td><input type="checkbox" aria-label={'选择 '+item.person+' '+item.day} checked={checked.has(item.id)} disabled={!item.reviewable || item.status!=='pending'}
            onChange={e=>chooseRows([item],e.target.checked)}/></td>}
          <td>{item.person}</td><td><time dateTime={item.day}>{item.day}</time></td><td><Markdown renderedOnly source={item.work}/></td>
          <td className="ts-plan">{item.plan}</td><td>{item.status==='historical'?'—':hours(item.units)+' h'}</td>
          <td><Events events={item.events.filter(e=>e.text).slice(-1)}/>
            {item.events.filter(e=>e.text).length>1 && <details><summary>更早批注</summary><Events events={item.events.filter(e=>e.text).slice(0,-1)}/></details>}</td>
          <td><div className="ts-inline">{canReview && item.reviewable && item.status==='pending'?<>
            <Button tone="success" disabled={mutation.isPending} onClick={()=>action('approved',[item])}>通过</Button>
            <Button tone="danger" disabled={mutation.isPending} onClick={()=>openReject([item])}>拒绝</Button>
          </>:<ReportStatus status={item.status}/>}
            {canReview && !item.reviewable && item.status!=='historical' && <small>休息日 · 只读</small>}
            {canReview && item.reviewable && <Button tone="info" onClick={()=>{setComment('');setFailure('');setOverlay({row:item});}}>批注</Button>}</div>
          </td></tr>)}
        {!query.data.items.length && <tr><td colSpan={canReview?8:7}>当前筛选范围内暂无明细。</td></tr>}
      </tbody></table></div>
      <footer className="ts-inline ts-between ts-pagination"><span>共 {query.data.total} 条</span><div className="ts-inline">
        <label>每页 <select value={size} onChange={e=>{setSize(Number(e.target.value));updatePage(0);}}>{[10,20,50].map(n=><option key={n}>{n}</option>)}</select> 条</label>
        <Button aria-label="上一页" disabled={activePage===0} onClick={()=>updatePage(activePage-1)}>‹</Button>
        <span>第 {activePage+1} / {count} 页</span>
        <Button aria-label="下一页" disabled={activePage+1>=count} onClick={()=>updatePage(activePage+1)}>›</Button></div>
      </footer></>}
    {reject && overlay?.targets && <Dialog title="拒绝工时" variant="confirm" tone="danger" confirm="确认拒绝" confirmDisabled={mutation.isPending || !rejectDraft.trim()}
      onClose={()=>setOverlay(undefined)} onSubmit={()=>{action('rejected',overlay.targets ?? [],rejectDraft);return {keepOpen:true};}}>
      <p>{name} · {overlay.targets.length} 条明细</p>
      <TextArea label="拒绝原因" required value={rejectDraft} onChange={e=>setRejectDraft(e.target.value)} maxLength={4000} rows={4}/>
      {failure && <p role="alert">{failure}</p>}
    </Dialog>}
    {row && <Dialog title="日报批注" description={[name,row.person,row.day,hours(row.units)+' h',statuses[row.status]].join(' · ')}
      variant="form" confirm="保存批注" confirmDisabled={!comment.trim() || mutation.isPending}
      extraActions={row.status==='pending'?reviewActions:undefined} onClose={()=>setOverlay(undefined)}
      onSubmit={(_,submitter)=>{
        if(mutation.isPending)return {keepOpen:true};
        const chosen=submitter?.getAttribute('value');
        if(chosen==='reject')openReject([row],comment);
        else if(chosen==='approve')action('approved',[row],comment);
        else if(comment.trim())action('comment',[row],comment);
        return {keepOpen:true};
      }}>
      <strong>工作内容</strong><Markdown renderedOnly source={row.work}/><p className="ts-plan"><strong>明天计划</strong> {row.plan}</p>
      <Events events={row.events}/><TextArea label="批注意见" value={comment} onChange={e=>setComment(e.target.value)} rows={3} maxLength={4000}/>
      {failure && <p role="alert">{failure}</p>}
    </Dialog>}
  </div>;
}

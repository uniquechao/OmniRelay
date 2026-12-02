import {useCallback,useEffect,useLayoutEffect,useMemo,useRef,useState,type RefObject} from 'react';
import {useMutation,useQuery,useQueryClient} from '@tanstack/react-query';
import {Button,DateStrip,Loading,PageHeading,Status,TextArea,notify} from '../../ui/components/Elements';
import {Markdown} from '../../ui/components/Content';
import {SearchSelect} from '../../ui/components/Widgets';
import type {Guard} from '../workbench/Account';
import {calendarSchema,errorText,hours,initialDay,reportSchema,shiftDay,statuses,timesheet,type DraftEntry,type Project,type Report,type ReviewEvent} from './api';

const newEntry=(project_id=''):DraftEntry=>({project_id,units:0,work:'',plan:''});
const withKey=(value:DraftEntry)=>({key:crypto.randomUUID(),value});
function editableEntries(report:Report) {
  return report.entries.length?report.entries.map(({project_id,units,work,plan})=>({project_id,units,work,plan})):[newEntry(report.preferred)];
}
const tone={draft:'pending',pending:'warning',approved:'success',rejected:'danger',historical:'pending'} as const;
export function ReportStatus({status}:{status:keyof typeof statuses}) {
  return <Status tone={tone[status]}>{statuses[status]}</Status>;
}
export function Events({events}:{events:ReviewEvent[]}) {
  return <>{events.map((event,i)=><p className={event.kind==='rejected'?'ts-reason':undefined} key={i}>
    <strong>{event.kind==='comment'?'批注':event.kind==='approved'?'审核通过':'拒绝原因'}</strong>
    {' · '}{event.actor}{event.role && ' · '+event.role}{event.at && ' · '+new Date(event.at).toLocaleString('zh-CN')}
    {event.text && <span>{event.text}</span>}
  </p>)}</>;
}
export function ReportPage({hash,h5=false,guard}:{hash:string;h5?:boolean;guard?:RefObject<Guard>}) {
  const [day,setDay]=useState(()=>initialDay(hash));
  const saveBeforeLeaving=useRef<()=>Promise<boolean>>(async()=>true);
  const key=['timesheet','report',day];
  const report=useQuery({queryKey:key,queryFn:({signal})=>timesheet('/report?day='+day,reportSchema,{signal})});
  useLayoutEffect(()=>{
    if(!guard)return;
    const current:Guard={confirmNavigation:()=>saveBeforeLeaving.current()};
    guard.current=current;
    return ()=>{if(guard.current===current)guard.current={};};
  },[guard]);
  async function chooseDay(value:string) {
    if(value===day || (report.data && value>report.data.today))return;
    if(await saveBeforeLeaving.current())setDay(value);
  }
  return <section className={'ts-page'+(h5?' ts-h5':'')}>
    <PageHeading title={h5?'工时日报':'填写日报'}/>
    {report.isPending?<Loading/>:report.isError?<p role="alert">{errorText(report.error)} <Button onClick={()=>void report.refetch()}>重试</Button></p>:
      <div className={'ts-report-layout'+(h5?' ts-report-mobile':'')}>
        <div className="sheet ts-report">
          <header className="ts-report-head"><div className="ts-inline"><h2>工作日报</h2><ReportStatus status={report.data.status}/></div>
            <div className="ts-inline ts-report-meta">
              <span>{report.data.person}{report.data.channel && report.data.status!=='historical' && ' · '+report.data.channel}</span>
              {report.data.status==='historical'?<span>未记录工时</span>:
                <span>累计工时 <strong>{hours(report.data.entries.reduce((sum,line)=>sum+line.units,0))} h</strong></span>}
            </div>
            <div className="ts-inline"><DateStrip mode="day" value={day} onChange={value=>void chooseDay(value)}/>{h5 && <div className="ts-inline">
              {['前天','昨天','今天'].map((text,i)=><Button key={text} aria-pressed={day===shiftDay(report.data.today,i-2)} onClick={()=>void chooseDay(shiftDay(report.data.today,i-2))}>{text}</Button>)}
            </div>}</div>
          </header>
          <ReportEditor key={day+':'+(report.data.status==='draft'?'draft':report.data.version)} report={report.data} h5={h5} saveBeforeLeaving={saveBeforeLeaving}/>
        </div>
        {!h5 && <Calendar day={day} today={report.data.today} onChange={value=>void chooseDay(value)}/>}
      </div>}
  </section>;
}
function Calendar({day,today,onChange}:{day:string;today:string;onChange:(day:string)=>void}) {
  const [browsed,setBrowsed]=useState<string>();
  const month=browsed ?? day.slice(0,7);
  const data=useQuery({queryKey:['timesheet','calendar',month],queryFn:({signal})=>timesheet('/calendar?month='+month,calendarSchema,{signal})});
  const first=month+'-01';
  const offset=(new Date(first+'T00:00:00Z').getUTCDay()+6)%7;
  const kinds={missing:'该填未填',partial:'未填满',off:'不需要填',complete:'填写完成',approved:'审核通过',rejected:'拒绝',future:'未到填报日'};
  function move(step:number) {
    const value=new Date(first+'T00:00:00Z');value.setUTCMonth(value.getUTCMonth()+step);
    setBrowsed(value.toISOString().slice(0,7));
  }
  return <aside className="sheet ts-calendar" aria-label="填报日历">
    <div className="ts-inline ts-between"><h2>填报日历</h2><Button onClick={()=>{setBrowsed(undefined);onChange(today);}}>今天</Button></div>
    <div className="ts-inline ts-between"><Button aria-label="上个月" onClick={()=>move(-1)}>‹</Button><strong>{month.replace('-',' 年 ')} 月</strong><Button aria-label="下个月" onClick={()=>move(1)}>›</Button></div>
    <div className="ts-calendar-grid">
      {[...'一二三四五六日'].map(d=><span key={d}>{d}</span>)}
      {Array.from({length:offset},(_,i)=><span key={'empty'+i}/>)}
      {data.data?.map(item=><Button key={item.day} disabled={item.kind==='future'} data-kind={item.kind} aria-pressed={day===item.day}
        aria-label={item.day+' '+kinds[item.kind]+' '+hours(item.units)+' 小时'} onClick={()=>onChange(item.day)}>
        {Number(item.day.slice(-2))}{item.kind==='approved'?' ✓':''}
      </Button>)}
    </div>
    {data.isError && <p role="alert">{errorText(data.error)}</p>}
  </aside>;
}
type ReportWrite={action:string;body:unknown;quiet?:boolean};
function ReportEditor({report,h5,saveBeforeLeaving}:{report:Report;h5:boolean;saveBeforeLeaving:RefObject<()=>Promise<boolean>>}) {
  const cache=useQueryClient();
  const [rows,setRows]=useState(()=>editableEntries(report).map(withKey));
  const [edit,setEdit]=useState<string>();
  const [correction,setCorrection]=useState<DraftEntry>();
  const [message,setMessage]=useState('');
  const pending=useRef<Promise<Report>|undefined>(undefined);
  const choices=useMemo(()=>report.projects.map(project=>({id:project.id,label:project.name,detail:project.code})),[report.projects]);
  const mutation=useMutation({
    mutationFn:({action,body}:ReportWrite)=>timesheet('/'+action,reportSchema,{method:'POST',body}),
    onSuccess:(saved,request)=>{
      cache.setQueryData(['timesheet','report',saved.day],saved);
      void cache.invalidateQueries({queryKey:['timesheet','calendar']});
      setMessage('');
      if(!request.quiet)notify('success',request.action==='draft'?'草稿已保存':request.action==='correct'?'已重新提交，等待审核':'当日日报已提交');
    },
    onError:error=>setMessage(errorText(error)),
  });
  const entries=useMemo(()=>rows.map(row=>row.value),[rows]);
  const total=entries.reduce((sum,line)=>sum+line.units,0);
  const reportTotal=report.entries.reduce((sum,line)=>sum+line.units,0);
  const channel=h5?'feishu':'web';
  const editable=report.status==='draft' && report.required && report.workday && report.day<=report.today;
  const dirty=JSON.stringify(entries)!==JSON.stringify(editableEntries(report));
  const {mutateAsync,isPending,isError}=mutation;
  const draftWrite=useCallback((version:number):ReportWrite=>({
    action:'draft',quiet:true,body:{day:report.day,version,entries,channel},
  }),[report.day,entries,channel]);
  const write=useCallback((request:ReportWrite)=>{
    if(pending.current)return pending.current;
    const task=mutateAsync(request).finally(()=>{pending.current=undefined;});
    pending.current=task;
    return task;
  },[mutateAsync]);
  useLayoutEffect(()=>{
    const save=async()=>{
      try {
        const latest=await pending.current ?? report;
        if(!editable || latest.status!=='draft' || JSON.stringify(entries)===JSON.stringify(editableEntries(latest)))return true;
        if(total>800 || entries.some(line=>line.units<0)){
          setMessage('请调整工时后再切换日期或页面。');
          return false;
        }
        await write(draftWrite(latest.version));
        return true;
      }catch{return false;}
    };
    saveBeforeLeaving.current=save;
    return ()=>{if(saveBeforeLeaving.current===save)saveBeforeLeaving.current=async()=>true;};
  });
  useEffect(()=>{
    if(!editable || !dirty)return;
    const warn=(event:BeforeUnloadEvent)=>event.preventDefault();
    window.addEventListener('beforeunload',warn);
    return ()=>window.removeEventListener('beforeunload',warn);
  },[editable,dirty]);
  useEffect(()=>{
    if(!editable || !dirty || isPending || isError || total>800 || entries.some(line=>line.units<0))return;
    const timer=window.setTimeout(()=>void write(draftWrite(report.version)).catch(()=>{}),650);
    return ()=>window.clearTimeout(timer);
  },[editable,dirty,isPending,isError,total,entries,report.version,write,draftWrite]);
  function submit(e:{preventDefault():void},action='submit') {
    e.preventDefault();
    setMessage('');
    if(total>800){setMessage('当天累计不能超过 8 小时。');if(h5)notify('error','当天累计不能超过 8 小时，请调整工时。');return;}
    if(action==='submit' && entries.some(line=>!line.project_id || line.units<=0 || !line.work.trim() || !line.plan.trim())){
      setMessage('请为每个项目填写项目、有效工时、今日成果和明天计划。');return;
    }
    void write({action,body:{day:report.day,version:report.version,entries,channel}}).catch(()=>{});
  }
  if(report.status!=='draft')return <div className="ts-receipts">
    {report.entries.map(line=><section key={line.id} className="ts-receipt">
      <div className="ts-inline ts-between"><strong>{line.project_name}{line.status!=='historical' && ' · '+hours(line.units)+' h'}</strong><ReportStatus status={line.status}/></div>
      {edit===line.id && correction?<form onSubmit={e=>{
        e.preventDefault();setMessage('');
        if(reportTotal-line.units+correction.units>800){setMessage('当天累计不能超过 8 小时。');if(h5)notify('error','当天累计不能超过 8 小时。');return;}
        void write({action:'correct',body:{day:report.day,version:report.version,id:line.id,...correction}}).catch(()=>{});
      }}>
        <EntryFields value={correction} onChange={setCorrection}/>
        <p role="alert">{message}</p><div className="ts-inline"><Button type="submit" tone="primary" busy={mutation.isPending}>重新提交</Button>
        <Button onClick={()=>{setEdit(undefined);setMessage('');}}>取消</Button></div>
      </form>:<>
        <Markdown renderedOnly source={line.work}/>{line.plan && <p><strong>明天计划</strong> {line.plan}</p>}<Events events={line.events}/>
        {line.status==='rejected' && <Button onClick={()=>{setMessage('');setEdit(line.id);setCorrection({project_id:line.project_id,units:line.units,work:line.work,plan:line.plan});}}>修改并重新提交</Button>}
      </>}
    </section>)}
  </div>;
  if(!report.workday || !report.required || report.day>report.today) return <p className="ts-empty" role="status">
    {report.day>report.today?'未到填报日':report.workday?'当天无需填报':'休息日或节假日无需填报'}
  </p>;
  return <>
    <form className="ts-entry-form" onSubmit={e=>submit(e)}>
      <fieldset disabled={mutation.isPending && mutation.variables?.action!=='draft'} className="ts-fieldset">
        {rows.map(({key,value},i)=><ProjectEntry key={key} rowId={key} line={value} index={i} choices={choices} projects={report.projects} canRemove={entries.length>1}
          onChange={value=>setRows(all=>all.map(entry=>entry.key===key?{key,value}:entry))}
          onRemove={()=>setRows(all=>all.filter(entry=>entry.key!==key))}/>)}
        <Button onClick={()=>setRows(all=>[...all,withKey(newEntry())])} disabled={entries.length>=30}>＋ 添加项目</Button>
      </fieldset>
      <p role="alert" className="ts-reason">{message}</p>
      <footer className="ts-entry-actions">
        <span>当日合计 <strong>{hours(total)} h</strong> / 8 h</span>
        <Button disabled={mutation.isPending} onClick={e=>submit(e,'draft')}>保存草稿</Button>
        <Button type="submit" tone="primary" busy={mutation.isPending}>提交日报</Button>
      </footer>
    </form>
  </>;
}
function ProjectEntry({rowId,line,index,choices,projects,canRemove,onChange,onRemove}:{
  rowId:string;line:DraftEntry;index:number;choices:{id:string;label:string;detail:string}[];projects:Project[];canRemove:boolean;
  onChange:(line:DraftEntry)=>void;onRemove:()=>void;
}) {
  const [selected]=useState(()=>line.project_id?[line.project_id]:[]);
  const color=projects.findIndex(project=>project.id===line.project_id);
  return <section className="ts-entry" data-palette={(Math.max(0,color)%5)} aria-label={'项目明细 '+(index+1)}>
    <div className="ts-entry-project">
      <SearchSelect label="项目" name={'project-'+rowId} choices={choices} initial={selected} requireQuery inlineSelection
        placeholder="搜索项目名称或简称" onChange={ids=>onChange({...line,project_id:ids[0] ?? ''})}/>
      <div className="ts-inline">
        {color>=0 && <small translate="no">{projects[color].code}</small>}
        {canRemove && <Button aria-label={'移除项目 '+(index+1)} onClick={onRemove}>×</Button>}
      </div>
    </div>
    <EntryFields value={line} onChange={onChange}/>
  </section>;
}
function EntryFields({value,onChange}:{value:DraftEntry;onChange:(value:DraftEntry)=>void}) {
  const [preview,setPreview]=useState(false);
  return <>
    <div className="ts-inline ts-hours">
      <label>工时（h） <input type="number" min="0" max="8" step=".01" value={value.units?value.units/100:''}
        data-hour-band={value.units>800?'over':value.units>=700?'full':value.units>=450?'mid':value.units>=200?'part':value.units>0?'low':undefined}
        onChange={e=>onChange({...value,units:Math.round(Number(e.target.value)*100)})}/></label>
      {[1,4,5,8].map(h=><Button key={h} aria-pressed={value.units===h*100} onClick={()=>onChange({...value,units:h*100})}>{h}h</Button>)}
    </div>
    <div className="ts-note-fields"><div className="field">
      <div className="ts-inline ts-between"><strong>今日成果</strong><Button onClick={()=>setPreview(!preview)}>{preview?'编辑 Markdown':'预览 Markdown'}</Button></div>
      {preview?<Markdown renderedOnly source={value.work}/>:<textarea aria-label="今日成果" rows={4} maxLength={10000} value={value.work} onChange={e=>onChange({...value,work:e.target.value})}/>}
    </div><TextArea label="明天计划" rows={4} maxLength={4000} value={value.plan} onChange={e=>onChange({...value,plan:e.target.value})}/></div>
  </>;
}

import {useId,useLayoutEffect,useRef,useState} from 'react';
import {useMutation,useQuery,useQueryClient} from '@tanstack/react-query';
import {Button,Loading,PageHeading,notify} from '../../ui/components/Elements';
import {errorText,scopeSchema,timesheet,type Scope} from './api';

export function ScopePage() {
  const data=useQuery({queryKey:['timesheet','scope'],queryFn:({signal})=>timesheet('/scope',scopeSchema,{signal})});
  return <section className="ts-page"><PageHeading title="范围设置"/>
    {data.isPending?<Loading/>:data.isError?<p role="alert">{errorText(data.error)} <Button onClick={()=>void data.refetch()}>重试</Button></p>:
      <ScopeEditor data={data.data}/>}
  </section>;
}
function ScopeEditor({data}:{data:Scope}) {
  const cache=useQueryClient();
  const [edited,setEdited]=useState<string[]>();
  const [unit,setUnit]=useState('');
  const [keyword,setKeyword]=useState('');
  const [exempt,setExempt]=useState(false);
  const searchId=useId();
  const selected=new Set(edited ?? data.selected);
  const departments=new Map(data.departments.map(dept=>[dept.id,dept]));
  function path(id:string) {
    const nodes:string[]=[];
    while(id && !nodes.includes(id)){nodes.unshift(id);id=departments.get(id)?.parent_id ?? '';}
    return nodes;
  }
  function peopleIn(id:string) {
    return id ? data.people.filter(person=>person.department_ids.some(dept=>path(dept).includes(id))) : data.people;
  }
  function apply(people:Scope['people'],checked:boolean) {
    const next=new Set(selected);
    for(const person of people) {if(checked)next.add(person.id);else next.delete(person.id);}
    setEdited([...next]);
  }
  const dirty=data.selected.length!==selected.size || data.selected.some(id=>!selected.has(id));
  const mutation=useMutation({
    mutationFn:()=>timesheet('/scope',scopeSchema,{method:'PUT',body:{version:data.version,selected:[...selected]}}),
    onSuccess:saved=>{cache.setQueryData(['timesheet','scope'],saved);setEdited(undefined);void cache.invalidateQueries({queryKey:['timesheet']});notify('success','已保存提交范围');},
    onError:()=>void cache.invalidateQueries({queryKey:['timesheet','scope']}),
  });
  const ancestors=path(unit);
  const query=keyword.trim().toLocaleLowerCase();
  const folders=data.departments.filter(dept=>query?dept.name.toLocaleLowerCase().includes(query):dept.parent_id===unit);
  const visiblePeople=data.people.filter(person=>query?person.name.toLocaleLowerCase().includes(query):unit?person.department_ids.includes(unit):!person.department_ids.length);
  const current=peopleIn(unit);
  function tree(parent:string,level:number) {
    return data.departments.filter(dept=>dept.parent_id===parent).map(dept=><div key={dept.id} className="ts-tree-node" data-nested={level>0}>
      <Button aria-current={dept.id===unit?'location':undefined} onClick={()=>{setUnit(dept.id);setKeyword('');}}>
        {data.departments.some(child=>child.parent_id===dept.id)?(ancestors.includes(dept.id)?'⌄ ':'› '):''}{dept.name}
      </Button>
      {ancestors.includes(dept.id) && tree(dept.id,level+1)}
    </div>);
  }
  function check(all:Scope['people'],label:string) {
    const count=all.filter(person=>selected.has(person.id)).length;
    return <ScopeCheck label={label} checked={count>0 && count===all.length} mixed={count>0 && count<all.length}
      disabled={!all.length || mutation.isPending} onChange={value=>apply(all,value)}/>;
  }
  return <section className="sheet ts-scope" id="timesheet-scope">
    <header className="ts-inline ts-between"><h2>日报提交范围</h2><span>系统管理员</span></header>
    <div className="ts-scope-layout"><div className="ts-scope-directory">
      <nav aria-label="部门目录"><Button aria-current={unit===''?'location':undefined} onClick={()=>{setUnit('');setKeyword('');}}>全部部门</Button>{tree('',0)}</nav>
      <section aria-label="部门与成员"><div className="ts-inline ts-between ts-scope-head">
        <strong>{query?'搜索结果':departments.get(unit)?.name ?? '全部部门'}</strong>
        <label htmlFor={searchId} className="sr-only">搜索部门或成员</label>
        <input id={searchId} type="search" value={keyword} onChange={e=>setKeyword(e.target.value)} placeholder="搜索部门或成员"/>
      </div>
      {!query && <div className="ts-scope-row ts-all">{check(current,unit?'选择本部门及下属成员':'选择全部成员')}<span>{current.filter(p=>selected.has(p.id)).length} / {current.length} 人</span></div>}
      {folders.map(dept=><div className="ts-scope-row" key={dept.id}>
        {check(peopleIn(dept.id),'全选'+dept.name+'及下属成员')}
        <Button onClick={()=>{setUnit(dept.id);setKeyword('');}}>{dept.name} ›</Button>
        <span>{peopleIn(dept.id).filter(p=>selected.has(p.id)).length} / {peopleIn(dept.id).length} 人</span>
      </div>)}
      {visiblePeople.map(person=><div className="ts-scope-row" key={person.id}>{check([person],person.name)}<small>{query && person.department_ids.map(id=>path(id).map(x=>departments.get(x)?.name).join(' / ')).join(' · ')}</small></div>)}
      {query && !folders.length && !visiblePeople.length && <p role="status">没有找到匹配的部门或成员。</p>}
      </section>
    </div><aside className="ts-scope-preview"><h3>范围预览</h3><div className="ts-inline">
      <Button aria-pressed={!exempt} onClick={()=>setExempt(false)}>应交 {selected.size}</Button>
      <Button aria-pressed={exempt} onClick={()=>setExempt(true)}>免交 {data.people.length-selected.size}</Button>
    </div><ul>{data.people.filter(person=>selected.has(person.id)!==exempt).map(person=><li key={person.id}>
      <Button onClick={()=>{setKeyword(person.name);}}>{person.name}</Button></li>)}</ul></aside></div>
    <footer className="ts-inline ts-between"><span role="status">{dirty?'待保存':'已保存'} · 应交 {selected.size} 人，免交 {data.people.length-selected.size} 人</span>
      <Button tone="primary" busy={mutation.isPending} disabled={!dirty} onClick={()=>mutation.mutate()}>保存范围</Button></footer>
    {mutation.isError && <p role="alert">{errorText(mutation.error)}</p>}
  </section>;
}
function ScopeCheck({label,checked,mixed,disabled,onChange}:{label:string;checked:boolean;mixed:boolean;disabled:boolean;onChange:(checked:boolean)=>void}) {
  const ref=useRef<HTMLInputElement>(null);
  useLayoutEffect(()=>{if(ref.current)ref.current.indeterminate=mixed;},[mixed]);
  return <label><input ref={ref} type="checkbox" checked={checked} disabled={disabled} onChange={e=>onChange(e.target.checked)}/>{label}</label>;
}

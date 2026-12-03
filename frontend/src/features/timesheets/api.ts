import {client} from '../../api/session';
import {ApiError,type RequestOptions} from '../../api/session-client';
import {z} from '../../api/validation';

const id=z.string();
export const lineStatus=z.enum(['draft','pending','approved','rejected','historical']);
export const projectSchema=z.object({id,name:z.string(),code:z.string(),pending:z.boolean().optional()});
export const eventSchema=z.object({kind:z.enum(['comment','approved','rejected']),actor:z.string(),role:z.string(),text:z.string(),at:z.string()});
const lineSchema=z.object({
  id, project_id:id, project_name:z.string(), units:z.number().int(), work:z.string(), plan:z.string(),
  status:lineStatus, events:z.array(eventSchema),
});
export const reportSchema=z.object({
  day:z.string(), today:z.string(), person:z.string(), required:z.boolean(), workday:z.boolean(),
  status:lineStatus, channel:z.string(), version:z.number().int(), entries:z.array(lineSchema),
  preferred:z.string(), projects:z.array(projectSchema),
});
export const calendarSchema=z.array(z.object({
  day:z.string(), kind:z.enum(['missing','partial','off','complete','approved','rejected','future']), units:z.number(),
}));
export const reviewRowSchema=lineSchema.extend({day:z.string(),person:z.string(),version:z.number().int(),reviewable:z.boolean()});
export const reviewPageSchema=z.object({items:z.array(reviewRowSchema),total:z.number().int(),can_review:z.boolean()});
export const totalsSchema=z.object({approved:z.number(),period_approved:z.number(),period_pending:z.number()});
export const scopeSchema=z.object({
  version:z.number(), departments:z.array(z.object({id,name:z.string(),parent_id:z.string()})),
  people:z.array(z.object({id,name:z.string(),department_ids:z.array(id)})), selected:z.array(id),
});
export type Project = z.infer<typeof projectSchema>;
export type Report = z.infer<typeof reportSchema>;
export type ReviewRow = z.infer<typeof reviewRowSchema>;
export type ReviewEvent = z.infer<typeof eventSchema>;
export type Scope = z.infer<typeof scopeSchema>;
export type DraftEntry = Pick<z.infer<typeof lineSchema>,'project_id'|'units'|'work'|'plan'>;
export const statuses = {draft:'草稿',pending:'提交待审核',approved:'审核通过',rejected:'拒绝',historical:'历史日报'} as const;
export const hours = (units:number) => (units/100).toLocaleString('zh-CN',{maximumFractionDigits:2});
export function businessToday() {
  return new Intl.DateTimeFormat('en-CA',{timeZone:'Asia/Shanghai',year:'numeric',month:'2-digit',day:'2-digit'}).format(new Date());
}
export function shiftDay(day:string,offset:number) {
  const date=new Date(day+'T00:00:00Z');
  date.setUTCDate(date.getUTCDate()+offset);
  return date.toISOString().slice(0,10);
}
export function weekRange(day:string,mode:'day'|'week') {
  const weekday=(new Date(day+'T00:00:00Z').getUTCDay()+6)%7;
  return mode==='day'?[day,day]:[shiftDay(day,-weekday),shiftDay(day,6-weekday)];
}
export function initialDay(hash:string) {
  const value=new URLSearchParams(hash.split('?')[1]).get('day') ?? '';
  const parsed=new Date(value+'T00:00:00Z');
  return /^\d{4}-\d{2}-\d{2}$/.test(value) && Number.isFinite(+parsed) && parsed.toISOString().slice(0,10)===value ? value : businessToday();
}
export async function timesheet<T>(path:string,schema:z.ZodType<T>, options?:RequestOptions) {
  return schema.parse(await client.bind()('/api/v1/timesheets'+path,options));
}
export function errorText(error:unknown) {
  if(error instanceof ApiError) {
    const response=z.object({message:z.string()}).safeParse(error.data);
    if(response.success)return response.data.message;
  }
  return error instanceof Error ? error.message : '操作失败，请重试。';
}

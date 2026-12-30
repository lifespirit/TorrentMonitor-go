const id=location.pathname.split("/").pop(), path="/api/v1/browser/sessions/"+encodeURIComponent(id);
const $=id=>document.getElementById(id), screen=$("screen"), statusEl=$("status");
let sessions=[],profiles=[],selectedProfile="",current=null,framePending=false,previousURL="",input=Promise.resolve(),lastMove=0;
let addressDirty=false,navigationPending=false,tabOperation=false;
async function api(url,body){
 const opt=body===undefined?{}:{method:"POST",headers:{"Content-Type":"application/json"},body:JSON.stringify(body)};
 const r=await fetch(url,{...opt,cache:"no-store"});
 const j=await r.json().catch(()=>({}));if(!r.ok)throw Error(j.message||r.statusText);return j;
}
function opts(el,items,value){
 el.replaceChildren(...items.map(([v,label])=>{const o=document.createElement("option");o.value=v;o.textContent=label;return o}));
 el.value=value;
}
function report(e,success=false){const el=$("message");el.textContent=e.message||String(e);el.className="alert mb-0 "+(success?"alert-success":"alert-warning");el.hidden=false;}
function clearMessage(){$("message").hidden=true;$("message").textContent="";}
function updateControls(){
 const manual=current?.status==="needs_interaction", extra=!!current?.manual;
 const blocked=navigationPending||tabOperation;
 for(const name of ["navigate","address","back","forward","reload"])$(name).disabled=!manual||blocked;
 $("done").hidden=extra||!current;$("pause").hidden=extra||!current;
 $("done").disabled=!manual||blocked;$("pause").disabled=!current||manual||current.status==="busy"||blocked;
 $("close-tab").hidden=!extra;$("close-tab").disabled=blocked;
 $("new-tab").disabled=!selectedProfile||blocked;
 screen.hidden=!manual;$("empty-view").hidden=!!manual;
 $("empty-view").textContent=current?"Вкладка занята автоматическим опросом. Для просмотра включите ручной режим.":"Выберите или создайте вкладку этого профиля.";
}
function renderTabs(){
 const rows=sessions.filter(t=>t.profile===selectedProfile);
 $("tabs").replaceChildren(...rows.map(t=>{
  const a=document.createElement("a");
  a.className="nav-link"+(current?.id===t.id?" active":"");
  a.href=t.viewer_url;
  a.textContent=t.manual?(t.title||"Ручная вкладка"):t.tracker;
  a.title=t.url||a.textContent;
  if(current?.id===t.id)a.setAttribute("aria-current","page");
  return a;
 }));
}
async function refresh(){
 try{
  const result=await api("/api/v1/browser/sessions");sessions=result.items||[];profiles=result.profiles||[];
  const actual=sessions.find(t=>t.id===id);
  if(!selectedProfile)selectedProfile=actual?.profile||profiles[0]?.key||"";
  current=actual?.profile===selectedProfile?actual:null;
  opts($("profile"),profiles.map(p=>[p.key,p.label]),selectedProfile);
  const p=profiles.find(p=>p.key===selectedProfile);
  $("profile-status").className="badge "+(p?.running?"text-bg-success":"text-bg-secondary");
  $("profile-status").textContent=p?(p.running?"Запущен":"Остановлен")+" · "+p.platform:"";
  renderTabs();updateControls();
  statusEl.textContent=current?(current.manual?"Ручная вкладка":current.tracker+" · "+current.status)+(current.title?" · "+current.title:""):"Нет выбранной вкладки.";
  if(!addressDirty&&!navigationPending&&document.activeElement!==$("address"))$("address").value=current?.url==="about:blank"?"":(current?.url||"");
 }catch(e){statusEl.textContent=e.message||String(e)}
}
$("profile").onchange=()=>{
 selectedProfile=$("profile").value;
 const next=sessions.find(t=>t.profile===selectedProfile);
 if(next){location.assign(next.viewer_url);return}
 current=null;addressDirty=false;clearMessage();renderTabs();updateControls();refresh();
};
$("new-tab").onclick=async()=>{
 if(!selectedProfile||tabOperation)return;
 tabOperation=true;clearMessage();updateControls();statusEl.textContent="Открываю вкладку…";
 try{const t=await api("/api/v1/browser/manual-tabs",{profile:selectedProfile});location.assign(t.viewer_url)}
 catch(e){report(e);tabOperation=false;updateControls()}
};
$("close-tab").onclick=async()=>{
 if(!current?.manual||tabOperation)return;
 tabOperation=true;clearMessage();updateControls();
 try{await api(path+"/close",{});const next=sessions.find(t=>t.profile===selectedProfile&&t.id!==id);location.assign(next?.viewer_url||"/?page=browser")}
 catch(e){report(e);tabOperation=false;updateControls()}
};
$("pause").onclick=async()=>{clearMessage();try{await api(path+"/pause",{});await refresh()}catch(e){report(e)}};
$("done").onclick=async()=>{clearMessage();try{await api(path+"/done",{});await refresh();report("Ручной режим завершён; опрос продолжится при следующем запуске.",true)}catch(e){report(e)}};
for(const name of ["back","forward","reload"])$(name).onclick=async()=>{
 if(navigationPending||current?.status!=="needs_interaction")return;
 navigationPending=true;clearMessage();updateControls();
 try{await api(path+"/"+name,{});addressDirty=false;await refresh()}catch(e){report(e)}
 finally{navigationPending=false;updateControls()}
};
$("address").oninput=()=>{addressDirty=true;clearMessage()};
$("navigation").onsubmit=async e=>{
 e.preventDefault();
 if(navigationPending||current?.status!=="needs_interaction")return;
 const url=$("address").value.trim();
 addressDirty=true;navigationPending=true;clearMessage();updateControls();
 try{await api(path+"/navigate",{url});addressDirty=false;await refresh()}catch(e){report(e)}
 finally{navigationPending=false;updateControls()}
};
async function frame(){
 if(framePending||navigationPending||tabOperation||current?.status!=="needs_interaction")return;framePending=true;
 try{
  const r=await fetch(path+"/frame",{cache:"no-store"});if(!r.ok){const j=await r.json().catch(()=>({}));throw Error(j.message||r.statusText)}
  if(current?.status!=="needs_interaction")return;
  const next=URL.createObjectURL(await r.blob());screen.src=next;if(previousURL)URL.revokeObjectURL(previousURL);previousURL=next;
 }catch(e){if(!navigationPending)statusEl.textContent=e.message||String(e)}finally{framePending=false}
}
function send(event){if(current?.status!=="needs_interaction"||navigationPending||tabOperation)return;input=input.then(()=>api(path+"/input",event)).catch(report)}
function coords(e){const rect=screen.getBoundingClientRect();return {x:(e.clientX-rect.left)*screen.naturalWidth/rect.width,y:(e.clientY-rect.top)*screen.naturalHeight/rect.height}}
function mouse(e,type){if(!screen.naturalWidth)return;send({kind:"mouse",type,...coords(e),button:e.button===2?"right":e.button===1?"middle":"left",click_count:1})}
screen.onpointerdown=e=>{e.preventDefault();screen.focus();screen.setPointerCapture(e.pointerId);mouse(e,"mousePressed")};
screen.onpointerup=e=>{e.preventDefault();mouse(e,"mouseReleased")};
screen.onpointermove=e=>{if(e.buttons&&performance.now()-lastMove>100){lastMove=performance.now();mouse(e,"mouseMoved")}};
screen.oncontextmenu=e=>e.preventDefault();
screen.addEventListener("wheel",e=>{e.preventDefault();send({kind:"mouse",type:"mouseWheel",...coords(e),delta_x:e.deltaX,delta_y:e.deltaY})},{passive:false});
function mods(e){return (e.altKey?1:0)|(e.ctrlKey?2:0)|(e.metaKey?4:0)|(e.shiftKey?8:0)}
screen.onkeydown=e=>{
 e.preventDefault();
 if(e.key.length===1&&!e.ctrlKey&&!e.metaKey&&!e.altKey){send({kind:"keyboard",type:"insertText",text:e.key});return}
 send({kind:"keyboard",type:"rawKeyDown",key:e.key,code:e.code,windows_virtual_key_code:e.keyCode,modifiers:mods(e)});
};
screen.onkeyup=e=>{e.preventDefault();if(e.key.length!==1||e.ctrlKey||e.metaKey||e.altKey)send({kind:"keyboard",type:"keyUp",key:e.key,code:e.code,windows_virtual_key_code:e.keyCode,modifiers:mods(e)})};
screen.onpaste=e=>{e.preventDefault();const text=e.clipboardData?.getData("text");if(text)send({kind:"keyboard",type:"insertText",text})};
updateControls();refresh().then(frame);setInterval(refresh,2000);setInterval(frame,600);

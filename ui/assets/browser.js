const id=location.pathname.split("/").pop(), path="/api/v1/browser/sessions/"+encodeURIComponent(id);
const $=id=>document.getElementById(id), screen=$("screen"), statusEl=$("status");
let sessions=[], current=null, framePending=false, previousURL="", input=Promise.resolve(), lastMove=0;
let addressDirty=false, navigationPending=false;
async function api(url,body){
 const opt=body===undefined?{}:{method:"POST",headers:{"Content-Type":"application/json"},body:JSON.stringify(body)};
 const r=await fetch(url,{...opt,cache:"no-store"});
 const j=await r.json().catch(()=>({}));if(!r.ok)throw Error(j.message||r.statusText);return j;
}
function opts(el,items,value){
 el.replaceChildren(...items.map(([v,label])=>{const o=document.createElement("option");o.value=v;o.textContent=label;return o}));
 el.value=value;
}
function tabs(profile,selected){
 const rows=sessions.filter(t=>t.profile===profile);
 opts($("tracker"),rows.map(t=>[t.id,t.tracker]),selected||rows[0]?.id);
}
function report(e){const el=$("message");el.textContent=e.message||String(e);el.hidden=false;}
function clearMessage(){const el=$("message");el.textContent="";el.hidden=true;}
function updateNavigation(){
 const manual=current?.status==="needs_interaction";
 $("navigate").disabled=!manual||navigationPending;
 $("done").disabled=!manual||navigationPending;
 $("address").disabled=!manual||navigationPending;
}
async function refresh(){
 try{
  const result=await api("/api/v1/browser/sessions");sessions=result.items||[];
  current=sessions.find(t=>t.id===id);if(!current)throw Error("Вкладка закрыта. Откройте браузер из настроек трекера снова.");
  const profiles=new Map(sessions.map(t=>[t.profile,t.profile_label]));opts($("profile"),[...profiles],current.profile);tabs(current.profile,id);
  const manual=current.status==="needs_interaction";
  $("pause").disabled=manual||current.status==="busy";updateNavigation();
  statusEl.textContent=current.tracker+" · "+current.status+(current.title?" · "+current.title:"");
  if(!addressDirty&&!navigationPending&&document.activeElement!==$("address")&&current.url)$("address").value=current.url;
 }catch(e){statusEl.textContent=e.message||String(e)}
}
function switchTab(){const next=$("tracker").value;if(next&&next!==id)location.assign("/browser/session/"+encodeURIComponent(next));}
$("profile").onchange=()=>{tabs($("profile").value);switchTab()};
$("tracker").onchange=switchTab;
$("pause").onclick=async()=>{clearMessage();try{await api(path+"/pause",{});await refresh()}catch(e){report(e)}};
$("done").onclick=async()=>{clearMessage();try{await api(path+"/done",{});await refresh();report("Ручной режим завершён; опрос продолжится при следующем запуске.")}catch(e){report(e)}};
$("address").oninput=()=>{addressDirty=true;clearMessage()};
$("navigation").onsubmit=async e=>{
 e.preventDefault();
 if(navigationPending||current?.status!=="needs_interaction")return;
 const url=$("address").value.trim();
 addressDirty=true;navigationPending=true;clearMessage();updateNavigation();
 try{
  await api(path+"/navigate",{url});
  addressDirty=false;
  await refresh();
 }catch(e){report(e)}
 finally{navigationPending=false;updateNavigation()}
};
async function frame(){
 if(framePending||navigationPending||current?.status!=="needs_interaction")return;framePending=true;
 try{
  const r=await fetch(path+"/frame",{cache:"no-store"});if(!r.ok){const j=await r.json().catch(()=>({}));throw Error(j.message||r.statusText)}
  const next=URL.createObjectURL(await r.blob());screen.src=next;if(previousURL)URL.revokeObjectURL(previousURL);previousURL=next;
 }catch(e){if(!navigationPending)statusEl.textContent=e.message||String(e)}finally{framePending=false}
}
function send(event){if(current?.status!=="needs_interaction")return;input=input.then(()=>api(path+"/input",event)).catch(report)}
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
refresh().then(frame);setInterval(refresh,2000);setInterval(frame,600);

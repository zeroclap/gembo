const T=(x,y,s,c='',a='start',st='')=>`<text x="${x}" y="${y}" class="${c}" text-anchor="${a}" style="${st}">${s}</text>`;
const L=(x1,y1,x2,y2,c='var(--line)',w=1,d='')=>`<line x1="${x1}" y1="${y1}" x2="${x2}" y2="${y2}" stroke="${c}" stroke-width="${w}" stroke-dasharray="${d}"/>`;
const P=(d,c,w=2,dash='',f='none')=>`<path d="${d}" fill="${f}" stroke="${c}" stroke-width="${w}" stroke-dasharray="${dash}" stroke-linejoin="round" stroke-linecap="round"/>`;
const svg=(w,h,s)=>`<svg width="${w}" height="${h}" viewBox="0 0 ${w} ${h}">${s}</svg>`;
const rng=s=>()=>((s=Math.imul(s^s>>>15,1|s)+0x6D2B79F5|0,((s^s>>>14)>>>0)/4294967296));
const hash=s=>[...s].reduce((a,c)=>a*31+c.charCodeAt(0)|0,7);
const COL={BTC:'#E58A12',ETH:'#5C73D8',SOL:'#7B4FD9',SUI:'#3C8FE8',TIA:'#7A4BE0',WIF:'#B0784A',SEI:'#A23A3A',JUP:'#3A9E84',NEAR:'#3A3F3C',DOGE:'#B8962E',AVAX:'#D8433F',XRP:'#3F4A55',LINK:'#2F5BD0'};
const coin=(c,z=24)=>`<span class=dot style="width:${z}px;height:${z}px;font-size:${z*.42}px;background:${COL[c]}">${c[0]}</span>`;
const sgn=(v,d=2,u='')=>(v<0?'−':'+')+(u=='$'?'$':'')+Math.abs(v).toLocaleString('en-US',{minimumFractionDigits:d,maximumFractionDigits:d})+(u=='%'?'%':'');
const cl=v=>v<0?'neg':'pos';
// 21 payments that end at the current rate and average what the pair paid in 7 days
const pays=(c,rate,paidY)=>{const r=rng(hash(c)),m=paidY/1095,n=21;let a=[];for(let i=0;i<n;i++)a.push(m+(rate-m)*Math.pow(i/(n-1),3)*1+(r()-.5)*m*.55);a[n-1]=rate;const k=(m*n-rate)/(a.slice(0,-1).reduce((x,y)=>x+y,0));return a.map((v,i)=>i==n-1?v:v*k)};
const spark=(a,w=110,h=28)=>{const M=Math.max(...a),bw=w/a.length;return svg(w,h,a.map((v,i)=>`<rect x="${i*bw}" y="${h-v/M*(h-2)}" width="${bw-1.6}" height="${v/M*(h-2)}" rx="1" fill="var(--s1)"/>`).join(''))};
// hourly price gaps over 7 days: to enter and to leave, ending at the quotes of now
const gaps=(e,x,seed=5,n=168)=>{const r=rng(seed);let v=e*.9,a=[],b=[];for(let i=0;i<n;i++){v+=(e*1.05-v)*.06+(r()-.5)*.016;a.push(v)}const off=e-a[n-1];a=a.map((q,i)=>q+off*Math.pow(i/(n-1),2));b=a.map((q,i)=>q+(x-e)+(i==n-1?0:(r()-.5)*.004));return[a,b]};
// chart 1: price gap lines above, funding payments below, one time axis; right part is what is due
function market(w,h,o={}){const l=16,r=62,H1=o.h1||Math.round(h*.6),fut=o.fut??.24,now=l+(w-l-r)*(1-fut),[a,b]=gaps(.031,.044);const y0=30,ymin=-.02,ymax=.1,Y=v=>y0+(ymax-v)/(ymax-ymin)*(H1-y0),X=i=>l+(now-l)*i/(a.length-1);let s='';
if(fut)s+=`<rect x="${now}" y="0" width="${w-r-now}" height="${h-24}" fill="var(--next)"/>`;
[0,.03,.06,.09].forEach(v=>s+=L(l,Y(v),w-r,Y(v))+T(w-r+8,Y(v)+4,v.toFixed(2)+'%'));
const d=q=>'M'+q.map((v,i)=>X(i).toFixed(1)+' '+Y(v).toFixed(1)).join('L');
s+=P(d(b),'var(--s2)',1.8)+P(d(a),'var(--s1)',1.8);
s+=[[.031,'var(--s1)'],[.044,'var(--s2)']].map(([v,c])=>`<circle cx="${now}" cy="${Y(v)}" r="4" fill="${c}" stroke="var(--bg)" stroke-width="2"/>`).join('');
if(fut){s+=T(now+12,Y(.044)-6,'Leave +0.044%','i')+T(now+12,Y(.031)+16,'Enter +0.031%','i')}
const top=H1+30,base=h-34,mx=.036,p=pays('SUI',.03,21.4),slot=(now-l)/21,K=v=>base-v/mx*(base-top);
s+=T(l,H1+18,'Funding received, % per payment','','start');
[.03].forEach(v=>s+=L(l,K(v),w-r,K(v))+T(w-r+8,K(v)+4,'0.03%'));s+=L(l,base,w-r,base,'var(--mut)',1)+T(w-r+8,base+4,'0');
const bw=Math.min(15,slot-4);const XT=u=>now+(now-l)*u/168;p.forEach((v,i)=>{const x=XT(-6.53-(20-i)*8)+bw/2;s+=`<path d="M${x-bw/2} ${base}V${K(v)+3}q0 -3 3 -3h${bw-6}q3 0 3 3V${base}Z" fill="var(--bar)"/>`});
if(fut){for(let i=0;XT(1.47+i*8)+bw<w-r;i++){const x=XT(1.47+i*8)+bw/2;s+=`<rect x="${x-bw/2+.5}" y="${K(.03)+.5}" width="${bw-1}" height="${base-K(.03)-1}" rx="3" fill="none" stroke="var(--bar)" stroke-width="1.2"/>`}
s+=L(now,0,now,base,'var(--ink)',1.5)+T(now-10,16,'Paid and recorded','','end')+T(now+10,16,'Due, if the rate holds');}
['25 Dec','26 Dec','27 Dec','28 Dec','29 Dec','30 Dec','31 Dec'].forEach((t,i)=>{if(w>600||i%2==0)s+=T(XT(-158.53+i*24),h-12,t,'','middle')});
if(fut){s+=`<rect x="${now-22}" y="${h-28}" width="44" height="22" rx="11" fill="var(--ink)"/>`+T(now,h-13,'Now','','middle','fill:var(--bg);font-weight:600')}
return svg(w,h,s)}
// chart 2: what is left after costs, for a trade not opened yet
function project(w,h,big,c0=-28.75,e1='+$34.25',v1=34.25,e2='+$12.35',v2=12.35,bh=73.47,bt='Costs back, 3 d 1 h'){const l=34,r=big?64:58,t=14,b=h-20,ymin=-36,ymax=46,Y=v=>t+(ymax-v)/(ymax-ymin)*(b-t),X=u=>l+(w-l-r)*u/168;let s='';[-20,0,20,40].forEach(v=>s+=L(l,Y(v),w-r,Y(v),v?'var(--line)':'var(--mut)')+T(l-6,Y(v)+4,(v<0?'−':'')+'$'+Math.abs(v),'','end','font-size:11px'));
const st=p=>{let y=c0,d=`M${l} ${Y(y)}`;for(let i=0;i<21;i++){d+=`H${X(1.47+i*8)}`;y+=p;d+=`V${Y(y)}`}return d+`H${X(168)}`};
s+=P(st(41.10/21),'var(--mut)',2,'5 4')+P(st(3),'var(--s1)',2);
s+=T(w-r+6,Y(v1)+4,e1,'i')+T(w-r+6,Y(v2)+4,e2,'i');
s+=`<circle cx="${X(bh)}" cy="${Y(0)}" r="4.5" fill="var(--ink)" stroke="var(--bg)" stroke-width="2"/>`+T(X(bh)+(bh<60?2:-4),Y(0)-10,bt,'i','end','font-size:11px');
s+=T(l,h-5,'Now','','start','font-size:11px')+T(w-r,h-5,'7 Jan','','end','font-size:11px');return svg(w,h,s)}
// chart 3: an open position: funding less fees, and the size of each leg, one time axis
function result(w,h,o={}){const l=o.l??96,r=62,H1=o.h1||h-150,t0=0,open=9.2,nowH=110.53,end=o.end||140,X=u=>l+(w-l-r)*(u-open)/(end-open),ymin=-20,ymax=o.ymax||46,top=30,Y=v=>top+(ymax-v)/(ymax-ymin)*(H1-top);const now=X(nowH);let s=`<rect x="${now}" y="0" width="${w-r-now}" height="${h-24}" fill="var(--next)"/>`;
[-20,0,20,40].forEach(v=>s+=L(l,Y(v),w-r,Y(v),v?'var(--line)':'var(--mut)')+T(w-r+8,Y(v)+4,(v<0?'−':'')+'$'+Math.abs(v)));
const amt=[3.86,3.91,3.95,3.94,3.90,3.93,3.89,3.88,3.90,3.84,3.88,3.92];let v=-15.44,d=`M${X(open)} ${Y(v)}`;let pt=amt.map((q,i)=>[16+i*8,q]);pt.push([107.67,-1.2]);pt.sort((a,b)=>a[0]-b[0]).forEach(([u,q])=>{d+=`H${X(u)}`;v+=q;d+=`V${Y(v)}`});d+=`H${now}`;
let f=`M${now} ${Y(v)}`,z=v;for(let u=112;u<end;u+=8){f+=`H${X(u)}`;z+=3.9;f+=`V${Y(z)}`}f+=`H${w-r}`;
const ev=X(107.67);
s+=P(f,'var(--s1)',2,'5 4')+P(d,'var(--s1)',2);s+=`<circle cx="${now}" cy="${Y(v)}" r="4.5" fill="var(--s1)" stroke="var(--bg)" stroke-width="2"/>`;
if(!o.small)s+=T(X(open),Y(-20)+16,'Opened 27 Dec 09:12, $15.44 of fees');
s+=T(now-12,Y(v)-14,'+$30.16','i','end','font-size:14px')+T(now+10,Y(v)+20,o.small?'+$3.90 due':'16:00, +$3.90 due','i');
s+=T(now-10,16,'Recorded at both exchanges','','end')+T(now+10,16,'If rates hold');
const by=H1+(o.gap||26),bh=o.bh||26,row=(y,c,n1,n2,cut)=>{let q='';if(l>60)q+=T(20,y+bh/2-1,n1,'i')+T(20,y+bh/2+14,n2);const x0=X(open);if(!cut)q+=`<rect x="${x0}" y="${y}" width="${now-x0}" height="${bh}" rx="3" fill="${c}"/>`;else{const sh=bh*.16;q+=`<rect x="${x0}" y="${y}" width="${ev-x0-1}" height="${bh}" rx="3" fill="${c}"/><rect x="${ev+1}" y="${y+sh}" width="${now-ev-1}" height="${bh-sh}" fill="${c}"/>`}return q};
s+=row(by,'var(--s1)','Bybit','Long')+row(by+bh+16,'var(--s2)','OKX','Short',1);
s+=T(now+10,by+bh/2+4,'5.00 ETH','i')+T(now+10,by+bh+16+bh/2+4,o.small?'4.20 ETH':'4.20 ETH, 0.80 less','i','start','fill:var(--warn)');
s+=L(ev,Y(v)+4,ev,by+2*bh+22,'var(--warnln)',1.5,'4 3');
s+=L(now,0,now,h-24,'var(--ink)',1.5);
[['28 Dec',24],['29 Dec',48],['30 Dec',72],['31 Dec',96],['1 Jan',120]].filter((q,i)=>!o.small||i%2==0&&i<4).forEach(([t,u])=>s+=T(X(u),h-10,t,'','middle'));
s+=`<rect x="${now-22}" y="${h-26}" width="44" height="22" rx="11" fill="var(--ink)"/>`+T(now,h-11,'Now','','middle','fill:var(--bg);font-weight:600');
return svg(w,h,s)}
// chart 4: total over 30 days
function equity(w,h){const r=rng(41),n=31;let a=[];for(let i=0;i<n;i++)a.push(47598.10+612.30*(i/(n-1))+(i&&i<n-1?(r()-.45)*150:0));const l=8,R=62,X=i=>l+(w-l-R)*i/(n-1),mn=47400,mx=48400,Y=v=>14+(mx-v)/(mx-mn)*(h-46);let s='';[47500,48000].forEach(v=>s+=L(l,Y(v),w-R,Y(v))+T(w-R+8,Y(v)+4,'$'+v.toLocaleString('en-US')));const d='M'+a.map((v,i)=>X(i)+' '+Y(v)).join('L');s+=P(d,'var(--s1)',2)+`<circle cx="${X(n-1)}" cy="${Y(a[n-1])}" r="4.5" fill="var(--s1)" stroke="var(--bg)" stroke-width="2"/>`;[['1 Dec',0],['8 Dec',7],['15 Dec',14],['22 Dec',21],['31 Dec',30]].forEach(([t,i])=>s+=T(X(i),h-10,t,'',i==0?'start':i==30?'end':'middle'));return svg(w,h,s)}

"""CPU use of 50 sleeping threads."""
import threading,time,os
for _ in range(50): threading.Thread(target=lambda:time.sleep(3600),daemon=True).start()
a=os.times(); time.sleep(4); b=os.times(); print('50 sleeping threads use %.2f%% of a CPU'%((b[0]+b[1]-a[0]-a[1])/4*100),flush=True); os._exit(0)

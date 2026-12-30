# The program whose clock the inject clip changes: it prints the time every second.
import time

while True:
    print(time.strftime("%a %d %B %Y  %H:%M:%S", time.gmtime()), flush=True)
    time.sleep(1)

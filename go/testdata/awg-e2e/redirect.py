import socket, struct, threading, select

def run(c):
 try:
  original=c.getsockopt(socket.SOL_IP,80,16)
  port=struct.unpack('!H', original[2:4])[0]
  host=socket.inet_ntoa(original[4:8])
  upstream=socket.create_connection(('127.0.0.1',39101),timeout=10)
  upstream.sendall(f'CONNECT {host}:{port} HTTP/1.1\r\nHost: {host}:{port}\r\n\r\n'.encode())
  b=b''
  while b'\r\n\r\n' not in b:
   data=upstream.recv(1)
   if not data: return
   b+=data
  if b' 200 ' not in b.split(b'\r\n',1)[0]: return
  while True:
   ready,_,_=select.select([c,upstream],[],[],60)
   if not ready: return
   for a in ready:
    data=a.recv(65536)
    if not data: return
    (upstream if a is c else c).sendall(data)
 except (OSError,ValueError): pass
 finally:
  c.close()
  try: upstream.close()
  except (NameError,UnboundLocalError): pass

s=socket.socket();s.setsockopt(socket.SOL_SOCKET,socket.SO_REUSEADDR,1);s.bind(('127.0.0.1',39102));s.listen(128)
while True:
 c,_=s.accept();threading.Thread(target=run,args=(c,),daemon=True).start()

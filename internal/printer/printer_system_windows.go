// Copyright 2025-2027 肖其顿 (XIAO QI DUN)
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build windows

package printer

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// Windows MI本地会话返回码、数据类型、Win32权限错误码、PnP设备属性与CIM类常量
const (
	miResultOK                 = 0
	miResultAccessDenied       = 2
	miTypeUint32               = 5
	miTypeSint32               = 6
	miTypeString               = 13
	hrAccessDenied             = 0x80070005
	hrWbemAccessDenied         = 0x80041003
	win32ErrorAccessDenied     = 5
	crSuccess                  = 0x00000000
	crBufferSmall              = 0x0000001A
	cmLocateDevNodeNormal      = 0x00000000
	cmLocateDevNodePhantom     = 0x00000001
	devPropTypeString          = 0x00000012
	devPropTypeStringList      = 0x00002012
	wmiPrintNamespace          = `ROOT\StandardCimv2`
	wmiPrinterClass            = "MSFT_Printer"
	wmiAddByAdaptivePortMethod = "AddByAdaptivePort"
	miParametersClass          = "__PARAMETERS"
	wmiQueryDialectWQL         = "WQL"
	wsdPortRegistryPrefix      = `SYSTEM\CurrentControlSet\Control\Print\Monitors\WSD Port\Ports\`
)

// Windows原生WMI v2与配置管理器动态库句柄及IPP设备属性键
var (
	modMI                        = windows.NewLazySystemDLL("mi.dll")
	procMIApplicationInitializeV = modMI.NewProc("MI_Application_InitializeV1")
	modCfgMgr32                  = windows.NewLazySystemDLL("cfgmgr32.dll")
	procCMLocateDevNodeW         = modCfgMgr32.NewProc("CM_Locate_DevNodeW")
	procCMGetParent              = modCfgMgr32.NewProc("CM_Get_Parent")
	procCMGetDevNodePropW        = modCfgMgr32.NewProc("CM_Get_DevNode_PropertyW")
	devPKeyAepDeviceAddress      = devPropKey{
		fmtid: windows.GUID{Data1: 0x656A3BB3, Data2: 0xECC0, Data3: 0x43FD, Data4: [8]byte{0x84, 0x77, 0x4A, 0xE0, 0x40, 0x4A, 0x96, 0xCD}},
		pid:   4102,
	}
	devPKeyIppEndpointURL = devPropKey{
		fmtid: windows.GUID{Data1: 0xA35996AB, Data2: 0x11CF, Data3: 0x4935, Data4: [8]byte{0x8B, 0x61, 0xA6, 0x76, 0x10, 0x81, 0xEC, 0xDF}},
		pid:   12,
	}
)

// devPropKey 对应Windows devpropdef.h中DEVPROPKEY结构体内存布局
type devPropKey struct {
	fmtid windows.GUID
	pid   uint32
}

// miApplication 对应mi.h中MI_Application句柄结构体内存布局
type miApplication struct {
	reserved1 uint64
	reserved2 uintptr
	ft        *miApplicationFT
}

// miApplicationFT 对应mi.h中MI_ApplicationFT函数表布局
type miApplicationFT struct {
	close                          uintptr
	newSession                     uintptr
	newHostedProvider              uintptr
	newInstance                    uintptr
	newDestinationOptions          uintptr
	newOperationOptions            uintptr
	newSubscriptionDeliveryOptions uintptr
	newSerializer                  uintptr
	newDeserializer                uintptr
	newInstanceFromClass           uintptr
	newClass                       uintptr
}

// miSession 对应mi.h中MI_Session句柄结构体内存布局
type miSession struct {
	reserved1 uint64
	reserved2 uintptr
	ft        *miSessionFT
}

// miSessionFT 对应mi.h中MI_SessionFT函数表布局
type miSessionFT struct {
	close               uintptr
	getApplication      uintptr
	getInstance         uintptr
	modifyInstance      uintptr
	createInstance      uintptr
	deleteInstance      uintptr
	invoke              uintptr
	enumerateInstances  uintptr
	queryInstances      uintptr
	associatorInstances uintptr
	referenceInstances  uintptr
	subscribe           uintptr
	getClass            uintptr
	enumerateClasses    uintptr
	testConnection      uintptr
}

// miOperation 对应mi.h中MI_Operation句柄结构体内存布局
type miOperation struct {
	reserved1 uint64
	reserved2 uintptr
	ft        *miOperationFT
}

// miOperationFT 对应mi.h中MI_OperationFT函数表布局
type miOperationFT struct {
	close         uintptr
	cancel        uintptr
	getSession    uintptr
	getInstance   uintptr
	getIndication uintptr
	getClass      uintptr
}

// miInstance 对应mi.h中MI_Instance对象头部内存布局
type miInstance struct {
	ft *miInstanceFT
}

// miInstanceFT 对应mi.h中MI_InstanceFT函数表布局
type miInstanceFT struct {
	clone           uintptr
	destruct        uintptr
	delete          uintptr
	isA             uintptr
	getClassName    uintptr
	setNameSpace    uintptr
	getNameSpace    uintptr
	getElementCount uintptr
	addElement      uintptr
	setElement      uintptr
	setElementAt    uintptr
	getElement      uintptr
	getElementAt    uintptr
}

// miClass 对应mi.h中MI_Class对象头部内存布局
type miClass struct {
	ft *miClassFT
}

// miClassFT 对应mi.h中MI_ClassFT函数表布局
type miClassFT struct {
	getClassName         uintptr
	getNameSpace         uintptr
	getServerName        uintptr
	getElementCount      uintptr
	getElement           uintptr
	getElementAt         uintptr
	getClassQualifierSet uintptr
	getMethodCount       uintptr
	getMethodAt          uintptr
	getMethod            uintptr
	getParentClassName   uintptr
	getParentClass       uintptr
	delete               uintptr
	clone                uintptr
}

// miParameterSet 对应mi.h中MI_ParameterSet句柄结构体内存布局
type miParameterSet struct {
	reserved1 uint64
	reserved2 uintptr
	ft        *miParameterSetFT
}

// miQualifierSet 对应mi.h中MI_QualifierSet句柄结构体内存布局
type miQualifierSet struct {
	reserved1 uint64
	reserved2 uintptr
	ft        uintptr
}

// miParameterSetFT 对应mi.h中MI_ParameterSetFT函数表布局
type miParameterSetFT struct {
	getMethodReturnType uintptr
	getParameterCount   uintptr
	getParameterAt      uintptr
	getParameter        uintptr
}

// miValue 对应40字节的MI_Value联合体纯整数视图，避免Go GC扫描C堆指针
type miValue struct {
	raw [5]uint64
}

// miStringValue 用于读写MI_Value联合体中的UTF-16字符串指针成员
type miStringValue struct {
	ptr *uint16
	pad [4]uint64
}

// miPrinterRecord 保存从MI查询得到的系统打印队列克隆实例与关联端口名
type miPrinterRecord struct {
	instance *miInstance
	portName string
}

// QuerySystemPrinter 通过Windows原生mi.dll探测系统支持性及虚拟打印机安装状态
// 入参: targetURL 期望绑定的本机IPP服务地址
// 返回: SystemStatus 系统打印队列状态
func QuerySystemPrinter(targetURL string) SystemStatus {
	var status SystemStatus
	if modMI.Load() != nil {
		return status
	}
	err := runMI(func(app *miApplication, session *miSession) error {
		if !miHasAdaptiveIPPMethod(session) {
			return nil
		}
		status.Supported = true
		if !isSpoolerRunning() {
			return nil
		}
		status.Available = true
		rec, found, err := miFindPrinter(session, DefaultName, false)
		if err != nil {
			return err
		}
		if !found {
			return nil
		}
		status.Installed = true
		if targetURL == "" {
			return nil
		}
		curURL, err := miResolvePrinterURL(session, rec)
		if err != nil {
			return err
		}
		status.Complete = normalizeSystemIPPURL(curURL) == normalizeSystemIPPURL(targetURL)
		return nil
	})
	if err != nil && status.Supported {
		status.Error = err.Error()
	}
	return status
}

// InstallSystemPrinter 通过Windows原生mi.dll添加或更新唯一名称的系统IPP虚拟打印机
// 入参: targetURL 本机正在运行的IPP服务地址
// 返回: error 校验、权限或系统调用错误
func InstallSystemPrinter(targetURL string) error {
	cleanURL, err := validateSystemIPPURL(targetURL)
	if err != nil {
		return err
	}
	if modMI.Load() != nil {
		return errors.New("当前系统不支持自动添加虚拟打印机")
	}
	if !isSpoolerRunning() {
		return errors.New("Print Spooler服务未运行")
	}
	return runMI(func(app *miApplication, session *miSession) error {
		if !miHasAdaptiveIPPMethod(session) {
			return errors.New("当前系统不支持自动添加虚拟打印机")
		}
		rec, found, err := miFindPrinter(session, DefaultName, true)
		if err != nil {
			return err
		}
		if rec.instance != nil {
			defer miDeleteInstanceHandle(rec.instance)
		}
		if found {
			curURL, urlErr := miResolvePrinterURL(session, rec)
			if urlErr == nil && normalizeSystemIPPURL(curURL) == normalizeSystemIPPURL(cleanURL) {
				return nil
			}
			if delErr := miDeletePrinterInstance(session, rec.instance); delErr != nil {
				return delErr
			}
		}
		return miAddAdaptivePrinter(app, session, DefaultName, cleanURL)
	})
}

// UninstallSystemPrinter 通过Windows原生mi.dll移除系统中已添加的OFDGo虚拟打印机
// 返回: error 权限或系统调用错误
func UninstallSystemPrinter() error {
	if modMI.Load() != nil {
		return errors.New("当前系统不支持自动移除虚拟打印机")
	}
	if !isSpoolerRunning() {
		return errors.New("Print Spooler服务未运行")
	}
	return runMI(func(app *miApplication, session *miSession) error {
		if !miHasAdaptiveIPPMethod(session) {
			return errors.New("当前系统不支持自动移除虚拟打印机")
		}
		rec, found, err := miFindPrinter(session, DefaultName, true)
		if err != nil {
			return err
		}
		if rec.instance != nil {
			defer miDeleteInstanceHandle(rec.instance)
		}
		if !found {
			return nil
		}
		return miDeletePrinterInstance(session, rec.instance)
	})
}

// isSpoolerRunning 通过服务控制管理器检查Print Spooler是否处于运行状态
// 返回: bool 是否正在运行
func isSpoolerRunning() bool {
	scm, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return false
	}
	defer windows.CloseServiceHandle(scm)
	namePtr, err := windows.UTF16PtrFromString("Spooler")
	if err != nil {
		return false
	}
	svc, err := windows.OpenService(scm, namePtr, windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return false
	}
	defer windows.CloseServiceHandle(svc)
	var st windows.SERVICE_STATUS
	if err := windows.QueryServiceStatus(svc, &st); err != nil {
		return false
	}
	return st.CurrentState == windows.SERVICE_RUNNING
}

// runMI 在独立锁定线程中初始化mi.dll本地会话并执行回调
// 入参: fn 接收MI应用与会话句柄的回调函数
// 返回: error 初始化或回调错误
func runMI(fn func(app *miApplication, session *miSession) error) error {
	done := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		var app miApplication
		var initErr *miInstance
		r, _, _ := procMIApplicationInitializeV.Call(0, 0, uintptr(unsafe.Pointer(&initErr)), uintptr(unsafe.Pointer(&app)))
		if initErr != nil {
			defer miDeleteInstanceHandle(initErr)
		}
		if uint32(r) != miResultOK || app.ft == nil {
			done <- formatMIError("初始化系统管理接口失败", uint32(r), nil, initErr)
			return
		}
		defer syscall.SyscallN(app.ft.close, uintptr(unsafe.Pointer(&app)))
		var session miSession
		var sessErr *miInstance
		r, _, _ = syscall.SyscallN(
			app.ft.newSession,
			uintptr(unsafe.Pointer(&app)),
			0,
			0,
			0,
			0,
			uintptr(unsafe.Pointer(&sessErr)),
			uintptr(unsafe.Pointer(&session)),
		)
		if sessErr != nil {
			defer miDeleteInstanceHandle(sessErr)
		}
		if uint32(r) != miResultOK || session.ft == nil {
			done <- formatMIError("创建本地管理会话失败", uint32(r), nil, sessErr)
			return
		}
		defer syscall.SyscallN(session.ft.close, uintptr(unsafe.Pointer(&session)), 0, 0)
		done <- fn(&app, &session)
	}()
	return <-done
}

// miHasAdaptiveIPPMethod 检测MSFT_Printer类是否存在带IppUrl入参的AddByAdaptivePort方法
// 入参: session MI本地会话指针
// 返回: bool 是否具备原生IPP添加能力
func miHasAdaptiveIPPMethod(session *miSession) bool {
	nsPtr, err := windows.UTF16PtrFromString(wmiPrintNamespace)
	if err != nil {
		return false
	}
	clsPtr, err := windows.UTF16PtrFromString(wmiPrinterClass)
	if err != nil {
		return false
	}
	var op miOperation
	_, _, _ = syscall.SyscallN(
		session.ft.getClass,
		uintptr(unsafe.Pointer(session)),
		0,
		0,
		uintptr(unsafe.Pointer(nsPtr)),
		uintptr(unsafe.Pointer(clsPtr)),
		0,
		uintptr(unsafe.Pointer(&op)),
	)
	if op.ft == nil {
		return false
	}
	defer syscall.SyscallN(op.ft.close, uintptr(unsafe.Pointer(&op)))
	supported := false
	for {
		var cls *miClass
		var more uint8
		var opRes uint32
		var errMsg *uint16
		var details *miInstance
		r, _, _ := syscall.SyscallN(
			op.ft.getClass,
			uintptr(unsafe.Pointer(&op)),
			uintptr(unsafe.Pointer(&cls)),
			uintptr(unsafe.Pointer(&more)),
			uintptr(unsafe.Pointer(&opRes)),
			uintptr(unsafe.Pointer(&errMsg)),
			uintptr(unsafe.Pointer(&details)),
		)
		if uint32(r) != miResultOK {
			return false
		}
		if cls != nil && cls.ft != nil && !supported {
			supported = miClassHasMethodParam(cls, wmiAddByAdaptivePortMethod, "IppUrl")
		}
		if more == 0 {
			return opRes == miResultOK && supported
		}
	}
}

// miClassHasMethodParam 检查MI类定义中指定方法是否声明了目标参数
// 入参: cls MI类指针, methodName 方法名, paramName 参数名
// 返回: bool 是否存在目标方法与参数
func miClassHasMethodParam(cls *miClass, methodName, paramName string) bool {
	methodPtr, err := windows.UTF16PtrFromString(methodName)
	if err != nil {
		return false
	}
	paramPtr, err := windows.UTF16PtrFromString(paramName)
	if err != nil {
		return false
	}
	var methodQuals miQualifierSet
	var paramSet miParameterSet
	var methodIndex uint32
	r, _, _ := syscall.SyscallN(
		cls.ft.getMethod,
		uintptr(unsafe.Pointer(cls)),
		uintptr(unsafe.Pointer(methodPtr)),
		uintptr(unsafe.Pointer(&methodQuals)),
		uintptr(unsafe.Pointer(&paramSet)),
		uintptr(unsafe.Pointer(&methodIndex)),
	)
	if uint32(r) != miResultOK || paramSet.ft == nil {
		return false
	}
	var paramType uint32
	var refClass *uint16
	var paramQuals miQualifierSet
	var index uint32
	r, _, _ = syscall.SyscallN(
		paramSet.ft.getParameter,
		uintptr(unsafe.Pointer(&paramSet)),
		uintptr(unsafe.Pointer(paramPtr)),
		uintptr(unsafe.Pointer(&paramType)),
		uintptr(unsafe.Pointer(&refClass)),
		uintptr(unsafe.Pointer(&paramQuals)),
		uintptr(unsafe.Pointer(&index)),
	)
	return uint32(r) == miResultOK && paramType == miTypeString
}

// miFindPrinter 按精确打印机名称查询MSFT_Printer实例，并按需克隆实例供后续删除使用
// 入参: session MI本地会话指针, name 打印机名称, needClone 是否克隆实例
// 返回: miPrinterRecord 查询记录, bool 是否找到, error 查询错误
func miFindPrinter(session *miSession, name string, needClone bool) (miPrinterRecord, bool, error) {
	query := fmt.Sprintf("SELECT * FROM MSFT_Printer WHERE Name = '%s'", escapeWQL(name))
	var rec miPrinterRecord
	found := false
	err := miQueryInstances(session, query, "查询系统打印机失败", func(inst *miInstance) error {
		if found {
			return nil
		}
		rec.portName, _ = miGetStringElement(inst, "PortName")
		if needClone {
			cloned, cloneErr := miCloneInstance(inst)
			if cloneErr != nil {
				return cloneErr
			}
			rec.instance = cloned
		}
		found = true
		return nil
	})
	if err != nil {
		if rec.instance != nil {
			miDeleteInstanceHandle(rec.instance)
		}
		return miPrinterRecord{}, false, err
	}
	return rec, found, nil
}

// miResolvePrinterURL 按端口名、PnP设备IPP属性及自适应端口依次解析已绑定的IPP地址
// 入参: session MI本地会话指针, rec 打印机查询记录
// 返回: string 绑定的IPP地址, error 查询错误
func miResolvePrinterURL(session *miSession, rec miPrinterRecord) (string, error) {
	if isSystemIPPURLPrefix(rec.portName) {
		return strings.TrimSpace(rec.portName), nil
	}
	if pnpURL := resolveWindowsIPPPortURL(rec.portName); pnpURL != "" {
		return pnpURL, nil
	}
	return miFindAdaptivePortURL(session, rec.portName)
}

// resolveWindowsIPPPortURL 通过Windows配置管理器与WSD端口注册表解析IPP自适应端口绑定的真实地址
// 入参: portName 系统打印队列端口名
// 返回: string 解析到的IPP服务地址
func resolveWindowsIPPPortURL(portName string) string {
	cleanPort := strings.TrimSpace(portName)
	if cleanPort == "" || procCMLocateDevNodeW.Find() != nil || procCMGetDevNodePropW.Find() != nil {
		return ""
	}
	if procCMGetParent.Find() == nil {
		if childInst, ok := locateDevNode(`SWD\PRINTENUM\` + cleanPort); ok {
			var parentInst uint32
			r, _, _ := procCMGetParent.Call(uintptr(unsafe.Pointer(&parentInst)), uintptr(childInst), 0)
			if uint32(r) == crSuccess {
				if addr := readDevNodeIPPURL(parentInst); addr != "" {
					return addr
				}
			}
		}
	}
	if uuid := readWSDPortPrinterUUID(cleanPort); uuid != "" {
		if ippInst, ok := locateDevNode(`SWD\IPP\` + uuid); ok {
			if addr := readDevNodeIPPURL(ippInst); addr != "" {
				return addr
			}
		}
	}
	return ""
}

// readWSDPortPrinterUUID 从WSD端口监视器只读注册表读取指定端口对应的IPP设备UUID
// 入参: portName WSD自适应端口名称
// 返回: string 去除花括号后的设备UUID
func readWSDPortPrinterUUID(portName string) string {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, wsdPortRegistryPrefix+portName, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer key.Close()
	raw, _, err := key.GetStringValue("Printer UUID")
	if err != nil {
		return ""
	}
	return strings.Trim(strings.TrimSpace(raw), "{}")
}

// locateDevNode 通过cfgmgr32.dll按设备实例ID定位PnP设备节点句柄，在线缺失时回退探测离线节点
// 入参: instanceID Windows PnP设备实例ID
// 返回: uint32 设备节点句柄, bool 是否定位成功
func locateDevNode(instanceID string) (uint32, bool) {
	idPtr, err := windows.UTF16PtrFromString(instanceID)
	if err != nil {
		return 0, false
	}
	var devInst uint32
	r, _, _ := procCMLocateDevNodeW.Call(uintptr(unsafe.Pointer(&devInst)), uintptr(unsafe.Pointer(idPtr)), cmLocateDevNodeNormal)
	if uint32(r) == crSuccess {
		return devInst, true
	}
	r, _, _ = procCMLocateDevNodeW.Call(uintptr(unsafe.Pointer(&devInst)), uintptr(unsafe.Pointer(idPtr)), cmLocateDevNodePhantom)
	return devInst, uint32(r) == crSuccess
}

// readDevNodeIPPURL 依次读取SWD\IPP设备节点上的AEP设备地址与IPP端点地址属性
// 入参: devInst PnP设备节点句柄
// 返回: string 带有http或ipp前缀的服务地址
func readDevNodeIPPURL(devInst uint32) string {
	for _, key := range []devPropKey{devPKeyAepDeviceAddress, devPKeyIppEndpointURL} {
		if val := readDevNodeStringProperty(devInst, key); isSystemIPPURLPrefix(val) {
			return val
		}
	}
	return ""
}

// readDevNodeStringProperty 通过CM_Get_DevNode_PropertyW读取指定PnP设备节点的UTF-16字符串属性
// 入参: devInst PnP设备节点句柄, key 设备属性键
// 返回: string 属性字符串值
func readDevNodeStringProperty(devInst uint32, key devPropKey) string {
	var propType uint32
	var bufSize uint32
	r, _, _ := procCMGetDevNodePropW.Call(
		uintptr(devInst),
		uintptr(unsafe.Pointer(&key)),
		uintptr(unsafe.Pointer(&propType)),
		0,
		uintptr(unsafe.Pointer(&bufSize)),
		0,
	)
	if uint32(r) != crBufferSmall || bufSize < 2 {
		return ""
	}
	if propType != devPropTypeString && propType != devPropTypeStringList {
		return ""
	}
	buf := make([]uint16, (bufSize+1)/2)
	bufSize = uint32(len(buf) * 2)
	r, _, _ = procCMGetDevNodePropW.Call(
		uintptr(devInst),
		uintptr(unsafe.Pointer(&key)),
		uintptr(unsafe.Pointer(&propType)),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&bufSize)),
		0,
	)
	if uint32(r) != crSuccess || (propType != devPropTypeString && propType != devPropTypeStringList) {
		return ""
	}
	if propType == devPropTypeStringList {
		first := ""
		for len(buf) > 0 {
			end := 0
			for end < len(buf) && buf[end] != 0 {
				end++
			}
			if end == 0 {
				break
			}
			item := strings.TrimSpace(windows.UTF16ToString(buf[:end]))
			if item != "" {
				if isSystemIPPURLPrefix(item) {
					return item
				}
				if first == "" {
					first = item
				}
			}
			if end+1 >= len(buf) {
				break
			}
			buf = buf[end+1:]
		}
		return first
	}
	return strings.TrimSpace(windows.UTF16ToString(buf))
}

// miFindAdaptivePortURL 按端口名称查询MSFT_AdaptivePrinterPort绑定的IppUrl或DeviceURL
// 入参: session MI本地会话指针, portName 打印机端口名
// 返回: string 绑定的IPP地址, error 查询错误
func miFindAdaptivePortURL(session *miSession, portName string) (string, error) {
	if strings.TrimSpace(portName) == "" {
		return "", nil
	}
	query := fmt.Sprintf("SELECT * FROM MSFT_AdaptivePrinterPort WHERE Name = '%s'", escapeWQL(portName))
	var ippURL string
	found := false
	err := miQueryInstances(session, query, "查询打印机端口失败", func(inst *miInstance) error {
		if found {
			return nil
		}
		if raw, ok := miGetStringElement(inst, "IppUrl"); ok && isSystemIPPURLPrefix(raw) {
			ippURL = strings.TrimSpace(raw)
		} else if raw, ok := miGetStringElement(inst, "DeviceURL"); ok && isSystemIPPURLPrefix(raw) {
			ippURL = strings.TrimSpace(raw)
		}
		found = true
		return nil
	})
	if err != nil {
		return "", err
	}
	return ippURL, nil
}

// miQueryInstances 在ROOT\StandardCimv2命名空间执行同步WQL查询并遍历结果实例
// 入参: session MI本地会话指针, query WQL查询语句, errPrefix 错误前缀, visit 实例处理回调
// 返回: error 查询错误
func miQueryInstances(session *miSession, query, errPrefix string, visit func(inst *miInstance) error) error {
	nsPtr, err := windows.UTF16PtrFromString(wmiPrintNamespace)
	if err != nil {
		return err
	}
	dialectPtr, err := windows.UTF16PtrFromString(wmiQueryDialectWQL)
	if err != nil {
		return err
	}
	queryPtr, err := windows.UTF16PtrFromString(query)
	if err != nil {
		return err
	}
	var op miOperation
	_, _, _ = syscall.SyscallN(
		session.ft.queryInstances,
		uintptr(unsafe.Pointer(session)),
		0,
		0,
		uintptr(unsafe.Pointer(nsPtr)),
		uintptr(unsafe.Pointer(dialectPtr)),
		uintptr(unsafe.Pointer(queryPtr)),
		0,
		uintptr(unsafe.Pointer(&op)),
	)
	if op.ft == nil {
		return errors.New(errPrefix)
	}
	defer syscall.SyscallN(op.ft.close, uintptr(unsafe.Pointer(&op)))
	var visitErr error
	for {
		var inst *miInstance
		var more uint8
		var opRes uint32
		var errMsg *uint16
		var details *miInstance
		r, _, _ := syscall.SyscallN(
			op.ft.getInstance,
			uintptr(unsafe.Pointer(&op)),
			uintptr(unsafe.Pointer(&inst)),
			uintptr(unsafe.Pointer(&more)),
			uintptr(unsafe.Pointer(&opRes)),
			uintptr(unsafe.Pointer(&errMsg)),
			uintptr(unsafe.Pointer(&details)),
		)
		if uint32(r) != miResultOK {
			return formatMIError(errPrefix, uint32(r), errMsg, details)
		}
		if inst != nil && visitErr == nil {
			visitErr = visit(inst)
		}
		if more == 0 {
			if opRes != miResultOK {
				return formatMIError(errPrefix, opRes, errMsg, details)
			}
			return visitErr
		}
	}
}

// miAddAdaptivePrinter 通过MI_Session_Invoke调用MSFT_Printer::AddByAdaptivePort添加系统IPP虚拟打印机
// 入参: app MI应用句柄, session MI会话句柄, name 打印机名称, ippURL IPP服务地址
// 返回: error 调用或权限错误
func miAddAdaptivePrinter(app *miApplication, session *miSession, name, ippURL string) error {
	paramClsPtr, err := windows.UTF16PtrFromString(miParametersClass)
	if err != nil {
		return err
	}
	var inParams *miInstance
	r, _, _ := syscall.SyscallN(
		app.ft.newInstance,
		uintptr(unsafe.Pointer(app)),
		uintptr(unsafe.Pointer(paramClsPtr)),
		0,
		uintptr(unsafe.Pointer(&inParams)),
	)
	if uint32(r) != miResultOK || inParams == nil {
		return formatMIError("构造打印机参数失败", uint32(r), nil, nil)
	}
	defer miDeleteInstanceHandle(inParams)
	if err := miAddStringElement(inParams, "Name", name); err != nil {
		return err
	}
	if err := miAddStringElement(inParams, "IppUrl", ippURL); err != nil {
		return err
	}
	nsPtr, err := windows.UTF16PtrFromString(wmiPrintNamespace)
	if err != nil {
		return err
	}
	clsPtr, err := windows.UTF16PtrFromString(wmiPrinterClass)
	if err != nil {
		return err
	}
	methodPtr, err := windows.UTF16PtrFromString(wmiAddByAdaptivePortMethod)
	if err != nil {
		return err
	}
	var op miOperation
	_, _, _ = syscall.SyscallN(
		session.ft.invoke,
		uintptr(unsafe.Pointer(session)),
		0,
		0,
		uintptr(unsafe.Pointer(nsPtr)),
		uintptr(unsafe.Pointer(clsPtr)),
		uintptr(unsafe.Pointer(methodPtr)),
		0,
		uintptr(unsafe.Pointer(inParams)),
		0,
		uintptr(unsafe.Pointer(&op)),
	)
	if op.ft == nil {
		return errors.New("添加系统打印机失败")
	}
	defer syscall.SyscallN(op.ft.close, uintptr(unsafe.Pointer(&op)))
	var retCode uint32
	for {
		var inst *miInstance
		var more uint8
		var opRes uint32
		var errMsg *uint16
		var details *miInstance
		r, _, _ := syscall.SyscallN(
			op.ft.getInstance,
			uintptr(unsafe.Pointer(&op)),
			uintptr(unsafe.Pointer(&inst)),
			uintptr(unsafe.Pointer(&more)),
			uintptr(unsafe.Pointer(&opRes)),
			uintptr(unsafe.Pointer(&errMsg)),
			uintptr(unsafe.Pointer(&details)),
		)
		if uint32(r) != miResultOK {
			return formatMIError("添加系统打印机失败", uint32(r), errMsg, details)
		}
		if inst != nil && retCode == 0 {
			if code, ok := miGetUint32Element(inst, "ReturnValue"); ok && code != 0 {
				retCode = code
			}
		}
		if more == 0 {
			if opRes != miResultOK {
				return formatMIError("添加系统打印机失败", opRes, errMsg, details)
			}
			if retCode != 0 {
				return formatWin32Return("添加系统打印机失败", retCode)
			}
			return nil
		}
	}
}

// miDeletePrinterInstance 通过MI_Session_DeleteInstance删除已定位的MSFT_Printer系统实例
// 入参: session MI本地会话指针, inst 待删除的打印机克隆实例
// 返回: error 删除或权限错误
func miDeletePrinterInstance(session *miSession, inst *miInstance) error {
	if inst == nil {
		return nil
	}
	nsPtr, err := windows.UTF16PtrFromString(wmiPrintNamespace)
	if err != nil {
		return err
	}
	var op miOperation
	_, _, _ = syscall.SyscallN(
		session.ft.deleteInstance,
		uintptr(unsafe.Pointer(session)),
		0,
		0,
		uintptr(unsafe.Pointer(nsPtr)),
		uintptr(unsafe.Pointer(inst)),
		0,
		uintptr(unsafe.Pointer(&op)),
	)
	if op.ft == nil {
		return errors.New("移除系统打印机失败")
	}
	defer syscall.SyscallN(op.ft.close, uintptr(unsafe.Pointer(&op)))
	for {
		var outInst *miInstance
		var more uint8
		var opRes uint32
		var errMsg *uint16
		var details *miInstance
		r, _, _ := syscall.SyscallN(
			op.ft.getInstance,
			uintptr(unsafe.Pointer(&op)),
			uintptr(unsafe.Pointer(&outInst)),
			uintptr(unsafe.Pointer(&more)),
			uintptr(unsafe.Pointer(&opRes)),
			uintptr(unsafe.Pointer(&errMsg)),
			uintptr(unsafe.Pointer(&details)),
		)
		if uint32(r) != miResultOK {
			return formatMIError("移除系统打印机失败", uint32(r), errMsg, details)
		}
		if more == 0 {
			if opRes != miResultOK {
				return formatMIError("移除系统打印机失败", opRes, errMsg, details)
			}
			return nil
		}
	}
}

// miCloneInstance 克隆MI实例以延长其生命周期至当前MI操作关闭之后
// 入参: inst 源MI实例指针
// 返回: *miInstance 新克隆实例指针, error 克隆错误
func miCloneInstance(inst *miInstance) (*miInstance, error) {
	if inst == nil || inst.ft == nil {
		return nil, errors.New("无效的系统打印机实例")
	}
	var cloned *miInstance
	r, _, _ := syscall.SyscallN(inst.ft.clone, uintptr(unsafe.Pointer(inst)), uintptr(unsafe.Pointer(&cloned)))
	if uint32(r) != miResultOK || cloned == nil {
		return nil, formatMIError("复制系统打印机实例失败", uint32(r), nil, nil)
	}
	return cloned, nil
}

// miDeleteInstanceHandle 释放独立创建或克隆的MI实例内存
// 入参: inst MI实例指针
func miDeleteInstanceHandle(inst *miInstance) {
	if inst != nil && inst.ft != nil {
		_, _, _ = syscall.SyscallN(inst.ft.delete, uintptr(unsafe.Pointer(inst)))
	}
}

// miAddStringElement 向MI参数实例添加UTF-16字符串元素
// 入参: inst MI实例指针, name 属性名称, value 字符串值
// 返回: error 写入错误
func miAddStringElement(inst *miInstance, name, value string) error {
	nameUTF16, err := windows.UTF16FromString(name)
	if err != nil {
		return err
	}
	valueUTF16, err := windows.UTF16FromString(value)
	if err != nil {
		return err
	}
	val := miStringValue{ptr: &valueUTF16[0]}
	r, _, _ := syscall.SyscallN(
		inst.ft.addElement,
		uintptr(unsafe.Pointer(inst)),
		uintptr(unsafe.Pointer(&nameUTF16[0])),
		uintptr(unsafe.Pointer(&val)),
		miTypeString,
		0,
	)
	runtime.KeepAlive(nameUTF16)
	runtime.KeepAlive(valueUTF16)
	if uint32(r) != miResultOK {
		return formatMIError("设置打印机参数失败", uint32(r), nil, nil)
	}
	return nil
}

// miGetElement 读取MI实例中的原始属性联合体与类型标识
// 入参: inst MI实例指针, name 属性名称
// 返回: miValue 属性值联合体, uint32 类型标识, bool 是否读取成功
func miGetElement(inst *miInstance, name string) (miValue, uint32, bool) {
	if inst == nil || inst.ft == nil {
		return miValue{}, 0, false
	}
	namePtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return miValue{}, 0, false
	}
	var val miValue
	var valType uint32
	var flags uint32
	var index uint32
	r, _, _ := syscall.SyscallN(
		inst.ft.getElement,
		uintptr(unsafe.Pointer(inst)),
		uintptr(unsafe.Pointer(namePtr)),
		uintptr(unsafe.Pointer(&val)),
		uintptr(unsafe.Pointer(&valType)),
		uintptr(unsafe.Pointer(&flags)),
		uintptr(unsafe.Pointer(&index)),
	)
	return val, valType, uint32(r) == miResultOK
}

// miGetStringElement 读取MI实例中的字符串属性值
// 入参: inst MI实例指针, name 属性名称
// 返回: string 字符串属性值, bool 是否读取成功
func miGetStringElement(inst *miInstance, name string) (string, bool) {
	val, valType, ok := miGetElement(inst, name)
	if !ok || valType != miTypeString {
		return "", false
	}
	ptr := (*miStringValue)(unsafe.Pointer(&val)).ptr
	if ptr == nil {
		return "", true
	}
	return windows.UTF16PtrToString(ptr), true
}

// miGetUint32Element 读取MI实例中的32位整数属性值
// 入参: inst MI实例指针, name 属性名称
// 返回: uint32 数值, bool 是否读取成功
func miGetUint32Element(inst *miInstance, name string) (uint32, bool) {
	val, valType, ok := miGetElement(inst, name)
	if !ok || (valType != miTypeUint32 && valType != miTypeSint32) {
		return 0, false
	}
	return uint32(val.raw[0]), true
}

// isProcessElevated 判断当前Windows进程是否已具备管理员提权令牌
// 返回: bool 是否已提权
func isProcessElevated() bool {
	return windows.GetCurrentProcessToken().IsElevated()
}

// formatMIError 结合MI错误码、扩展错误实例与当前进程提权状态生成精准中文错误
// 入参: prefix 错误前缀, miRes MI返回码, errMsg MI错误消息指针, details 扩展错误实例
// 返回: error 格式化错误
func formatMIError(prefix string, miRes uint32, errMsg *uint16, details *miInstance) error {
	elevated := isProcessElevated()
	var code uint32
	var hasCode bool
	var detailMsg string
	var msgID string
	if details != nil {
		code, hasCode = miGetUint32Element(details, "error_Code")
		msgID, _ = miGetStringElement(details, "MessageID")
		if msg, ok := miGetStringElement(details, "Message"); ok {
			detailMsg = strings.TrimSpace(msg)
		}
		if detailMsg == "" {
			if desc, ok := miGetStringElement(details, "Description"); ok {
				detailMsg = strings.TrimSpace(desc)
			}
		}
	}
	if detailMsg == "" && errMsg != nil {
		detailMsg = strings.TrimSpace(windows.UTF16PtrToString(errMsg))
	}
	isDenied := miRes == miResultAccessDenied || (hasCode && (code == win32ErrorAccessDenied || code == hrAccessDenied || code == hrWbemAccessDenied)) || strings.Contains(strings.ToLower(msgID), "0x80070005")
	if isDenied && !elevated {
		return fmt.Errorf("%s: %w", prefix, ErrElevationRequired)
	}
	if detailMsg != "" {
		if hasCode && code != 0 {
			return fmt.Errorf("%s: %s (0x%08x)", prefix, detailMsg, code)
		}
		return fmt.Errorf("%s: %s", prefix, detailMsg)
	}
	if hasCode && code != 0 {
		return formatWin32Return(prefix, code)
	}
	return fmt.Errorf("%s (MI=%d)", prefix, miRes)
}

// formatWin32Return 将Win32或HRESULT返回码转换为Go错误
// 入参: prefix 错误前缀, code 返回码
// 返回: error 格式化错误
func formatWin32Return(prefix string, code uint32) error {
	if (code == win32ErrorAccessDenied || code == hrAccessDenied || code == hrWbemAccessDenied) && !isProcessElevated() {
		return fmt.Errorf("%s: %w", prefix, ErrElevationRequired)
	}
	if code&0xFFFF0000 == 0x80070000 {
		errno := syscall.Errno(code & 0xFFFF)
		if errno == windows.ERROR_ACCESS_DENIED && !isProcessElevated() {
			return fmt.Errorf("%s: %w", prefix, ErrElevationRequired)
		}
		return fmt.Errorf("%s: %w (0x%08x)", prefix, errno, code)
	}
	if code < 0x10000 {
		return fmt.Errorf("%s: %w", prefix, syscall.Errno(code))
	}
	return fmt.Errorf("%s (0x%08x)", prefix, code)
}

// escapeWQL 转义WQL单引号字面量中的反斜杠与单引号
// 入参: value 原始文本
// 返回: string 转义后的WQL文本
func escapeWQL(value string) string {
	escaped := strings.ReplaceAll(value, `\`, `\\`)
	return strings.ReplaceAll(escaped, `'`, `\'`)
}

# cmake/ggml_rpc.cmake
# Enables llama.cpp / ggml pure-TCP RPC backend and installs both the backend
# shared library and the RPC worker server binary into Ollama's bundle layout.

option(OLLAMA_ENABLE_P2P_RPC "Build Ollama with peer-to-peer GGML RPC over TCP" ON)

if(OLLAMA_ENABLE_P2P_RPC)
    # Force pure TCP transport (disable InfiniBand/RDMA dependency so standard
    # Ubuntu / Linux hosts do not require libibverbs at build or runtime).
    set(GGML_RPC ON CACHE BOOL "Enable ggml RPC backend" FORCE)
    set(GGML_RPC_NO_RDMA ON CACHE BOOL "Disable RDMA transport in ggml-rpc (TCP only)" FORCE)
    add_compile_definitions(GGML_RPC_NO_RDMA=1)

    message(STATUS "[p2p-rpc] GGML_RPC=ON (pure TCP, RDMA disabled)")

    # Helper macro invoked after add_subdirectory / FetchContent_MakeAvailable(llama_cpp)
    # so both target names (ggml-rpc-server or rpc-server) are installed consistently.
    macro(ollama_install_p2p_rpc_targets)
        set(_rpc_lib_dest "lib/ollama")
        if(DEFINED OLLAMA_INSTALL_DIR AND NOT "${OLLAMA_INSTALL_DIR}" STREQUAL "")
            set(_rpc_lib_dest "${OLLAMA_INSTALL_DIR}")
        endif()

        if(TARGET ggml-rpc)
            install(TARGETS ggml-rpc
                LIBRARY DESTINATION "${_rpc_lib_dest}" COMPONENT RPC
                RUNTIME DESTINATION "${_rpc_lib_dest}" COMPONENT RPC
            )
            message(STATUS "[p2p-rpc] Registered install target: ggml-rpc -> ${_rpc_lib_dest}")
        endif()

        if(TARGET ggml-rpc-server)
            set_target_properties(ggml-rpc-server PROPERTIES OUTPUT_NAME "ollama-rpc-server")
            install(TARGETS ggml-rpc-server
                RUNTIME DESTINATION "bin" COMPONENT RPC
            )
            message(STATUS "[p2p-rpc] Registered install target: ggml-rpc-server -> bin/ollama-rpc-server")
        elseif(TARGET rpc-server)
            set_target_properties(rpc-server PROPERTIES OUTPUT_NAME "ollama-rpc-server")
            install(TARGETS rpc-server
                RUNTIME DESTINATION "bin" COMPONENT RPC
            )
            message(STATUS "[p2p-rpc] Registered install target: rpc-server -> bin/ollama-rpc-server")
        else()
            message(WARNING "[p2p-rpc] Neither ggml-rpc-server nor rpc-server target found in llama.cpp CMake tree.")
        endif()
    endmacro()
endif()

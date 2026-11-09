cmake_minimum_required(VERSION 3.20)

# This is also a standalone, service-free project. Full server configuration
# remains authoritative for PostgreSQL, runtime-pool and lifecycle coverage.
if(CMAKE_SOURCE_DIR STREQUAL CMAKE_CURRENT_SOURCE_DIR)
  project(plinth_bridge_fuzz LANGUAGES C CXX)
  set(CMAKE_CXX_STANDARD 23)
  set(CMAKE_CXX_STANDARD_REQUIRED ON)
  set(CMAKE_CXX_EXTENSIONS OFF)
  set(CMAKE_EXPORT_COMPILE_COMMANDS ON)
  option(PLINTH_FUZZ "Build libFuzzer harnesses (Clang only)" ON)
  option(PLINTH_SANITIZERS "Enable AddressSanitizer + UndefinedBehaviorSanitizer" ON)
  if(NOT CMAKE_SYSTEM_NAME STREQUAL "Linux")
    message(FATAL_ERROR "Plinth QuickJS fuzzing requires Linux")
  endif()
  if(PLINTH_SANITIZERS)
    add_compile_options(-fsanitize=address,undefined -fno-omit-frame-pointer)
    add_link_options(-fsanitize=address,undefined)
  endif()
  get_filename_component(PLINTH_FUZZ_ROOT "${CMAKE_CURRENT_SOURCE_DIR}/../.." ABSOLUTE)
  include(FetchContent)
  # Match the production revision and both production patches. A regression
  # check compares these inputs with CMakeLists.txt and dependencies.json.
  set(PLINTH_QUICKJS_CSTRING_PATCH
      ${PLINTH_FUZZ_ROOT}/third_party/quickjs-patches/cstring-conversion-failure-leak.patch)
  set(PLINTH_QUICKJS_HTTP_MODULE_PATCH
      ${PLINTH_FUZZ_ROOT}/third_party/quickjs-patches/http-module-name-validation.patch)
  FetchContent_Declare(
    quickjs
    GIT_REPOSITORY https://github.com/quickjs-ng/quickjs.git
    GIT_TAG 3c051980ab7e783dfbfb1c70c014ce5e05ecf24c
    PATCH_COMMAND sh -c
      "git apply --reverse --check '${PLINTH_QUICKJS_CSTRING_PATCH}' 2>/dev/null \
       || git apply --whitespace=nowarn '${PLINTH_QUICKJS_CSTRING_PATCH}'"
    COMMAND sh -c
      "git apply --reverse --check '${PLINTH_QUICKJS_HTTP_MODULE_PATCH}' 2>/dev/null \
       || git apply --whitespace=nowarn '${PLINTH_QUICKJS_HTTP_MODULE_PATCH}'"
  )
  FetchContent_GetProperties(quickjs)
  if(NOT quickjs_POPULATED)
    FetchContent_Populate(quickjs)
    add_subdirectory(${quickjs_SOURCE_DIR} ${quickjs_BINARY_DIR} EXCLUDE_FROM_ALL)
  endif()
  add_library(plinth_quickjs INTERFACE)
  target_link_libraries(plinth_quickjs INTERFACE qjs)
  target_compile_options(qjs PRIVATE -w)
  find_package(OpenSSL REQUIRED)
  enable_testing()
else()
  set(PLINTH_FUZZ_ROOT ${CMAKE_SOURCE_DIR})
endif()

if(PLINTH_FUZZ)
  if(NOT CMAKE_CXX_COMPILER_ID STREQUAL "Clang")
    message(FATAL_ERROR "PLINTH_FUZZ=ON requires Clang")
  endif()
  if(NOT PLINTH_SANITIZERS)
    message(FATAL_ERROR "Bridge fuzzing requires PLINTH_SANITIZERS=ON to instrument QuickJS too")
  endif()
endif()

# Compile the actual production registrar and callbacks, with no replacement
# host functions and no dependency on the server's database or event loops.
add_library(plinth_crypto_fuzz_input STATIC
  crypto_fuzz_input.cpp
  ${PLINTH_FUZZ_ROOT}/src/kernel/js/sync_function.cpp
  ${PLINTH_FUZZ_ROOT}/src/kernel/js/stdlib/crypto_bindings.cpp
)
target_include_directories(plinth_crypto_fuzz_input PUBLIC
  ${CMAKE_CURRENT_SOURCE_DIR}
  ${PLINTH_FUZZ_ROOT}/src
)
target_link_libraries(plinth_crypto_fuzz_input PUBLIC
  plinth_quickjs OpenSSL::Crypto)

add_executable(plinth_crypto_fuzz_regression crypto_fuzz_regression.cpp)
target_link_libraries(plinth_crypto_fuzz_regression PRIVATE plinth_crypto_fuzz_input)
add_test(NAME plinth_tests_crypto_fuzz_replay
  COMMAND plinth_crypto_fuzz_regression ${CMAKE_CURRENT_SOURCE_DIR}/crypto_seeds)
set_tests_properties(plinth_tests_crypto_fuzz_replay PROPERTIES TIMEOUT 60)

find_package(Python3 COMPONENTS Interpreter REQUIRED)
add_test(NAME plinth_tests_crypto_fuzz_build_contract
  COMMAND ${Python3_EXECUTABLE} -B ${CMAKE_CURRENT_SOURCE_DIR}/build_contract_test.py)
set_tests_properties(plinth_tests_crypto_fuzz_build_contract PROPERTIES TIMEOUT 15)

if(PLINTH_FUZZ)
  target_compile_options(plinth_crypto_fuzz_input PRIVATE -fsanitize=fuzzer-no-link)
  target_compile_options(plinth_crypto_fuzz_regression PRIVATE -fsanitize=fuzzer-no-link)
  target_link_options(plinth_crypto_fuzz_regression PRIVATE -fsanitize=fuzzer-no-link)
  foreach(bridge IN ITEMS hash random_bytes timing_safe_equal)
    add_executable(plinth_fuzz_crypto_${bridge} crypto_fuzzer.cpp)
    target_compile_definitions(plinth_fuzz_crypto_${bridge} PRIVATE
      PLINTH_CRYPTO_FUZZ_${bridge}=1)
    target_compile_options(plinth_fuzz_crypto_${bridge} PRIVATE -fsanitize=fuzzer)
    target_link_options(plinth_fuzz_crypto_${bridge} PRIVATE -fsanitize=fuzzer)
    target_link_libraries(plinth_fuzz_crypto_${bridge} PRIVATE plinth_crypto_fuzz_input)
  endforeach()
endif()
